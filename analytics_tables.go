package main

const analyticsTablesSQL = analyticsVisitCohort + `, period_orders AS MATERIALIZED (
	SELECT o.*, GREATEST(0, round(total_price::double precision * 100)::bigint - COALESCE(delivery_cost, 0)::bigint * 100) sales_cents
	FROM "order" o WHERE o.is_deleted IS NOT TRUE AND o.status <> 'NotChecked'
		AND o.created_at >= $1 AND o.created_at < $2
), completed AS MATERIALIZED (
	SELECT * FROM period_orders WHERE status = 'Completed'
), line_prices AS (
	SELECT o.id order_id, op.variant_id, v.product_id, op.quantity, o.sales_cents,
		GREATEST(0, round(op.unit_price::double precision * 100)::bigint * op.quantity
			- COALESCE(op.analytics_promotion_discount_cents, 0)) net_price,
		op.unit_price IS NULL missing_price,
		op.analytics_promotion_id, op.analytics_promotion_discount_cents,
		jsonb_array_length(op.bundle_items) > 0 is_bundle
	FROM completed o JOIN order_product op ON op.order_id = o.id
	JOIN product_variant v ON v.id = op.variant_id
), allocated_lines AS (
	SELECT *, sum(net_price) OVER (PARTITION BY order_id) total,
		sum(net_price) OVER (PARTITION BY order_id ORDER BY variant_id ROWS UNBOUNDED PRECEDING) running,
		bool_or(missing_price) OVER (PARTITION BY order_id) incomplete
	FROM line_prices
), lines AS MATERIALIZED (
	SELECT *, CASE WHEN incomplete THEN NULL WHEN sales_cents = 0 THEN 0
		WHEN total > 0 THEN (round(sales_cents * running / total) -
			round(sales_cents * (running - net_price) / total))::bigint END amount
	FROM allocated_lines
), product_events AS (
	SELECT entity_id, count(*) FILTER (WHERE kind = 'product_view') views,
		count(*) FILTER (WHERE kind = 'price_reveal') clicks, count(*) FILTER (WHERE kind = 'cart_add') carts,
		bool_or(context = 'bundle') is_bundle
	FROM events WHERE kind IN ('product_view', 'price_reveal', 'cart_add') GROUP BY entity_id
), product_sales AS (
	SELECT product_id, count(DISTINCT order_id) orders, sum(quantity) units,
		CASE WHEN count(amount) = count(*) THEN sum(amount) END amount,
		bool_or(is_bundle) is_bundle
	FROM lines GROUP BY product_id
), product_rows AS (
	SELECT p.id, p.title label, p.brand_id, COALESCE(b.title, '') context,
		COALESCE(e.views, 0) views, COALESCE(e.clicks, 0) clicks, COALESCE(e.carts, 0) carts,
		COALESCE(s.orders, 0) orders, COALESCE(s.units, 0) units, s.amount "amountCents",
		COALESCE(e.is_bundle, false) OR COALESCE(s.is_bundle, false) OR jsonb_array_length(p.bundle_items) > 0 is_bundle
	FROM product p JOIN (
		SELECT entity_id id FROM product_events UNION SELECT product_id FROM product_sales
	) ids ON ids.id = p.id LEFT JOIN brand b ON b.id = p.brand_id
	LEFT JOIN product_events e ON e.entity_id = p.id LEFT JOIN product_sales s ON s.product_id = p.id
), brand_orders AS (
	SELECT pr.brand_id, count(DISTINCT l.order_id) orders FROM product_rows pr
	JOIN lines l ON l.product_id = pr.id GROUP BY pr.brand_id
), brand_rows AS (
	SELECT context label, sum(views) views, sum(clicks) clicks, sum(carts) carts, COALESCE(bo.orders, 0) orders,
		sum(units) units, CASE WHEN bool_and(units = 0 OR "amountCents" IS NOT NULL) THEN sum("amountCents") END "amountCents"
	FROM product_rows p LEFT JOIN brand_orders bo ON bo.brand_id = p.brand_id
	WHERE p.brand_id IS NOT NULL GROUP BY p.brand_id, context, bo.orders
), delivery_orders AS (
	SELECT CASE WHEN delivery_method = 'standart' THEN 'store_courier'
		 WHEN delivery_method = 'post' AND is_courier_delivery THEN 'europost_courier'
		 WHEN delivery_method = 'post' THEN 'europost' WHEN delivery_method = 'pickup' THEN 'pickup'
		 ELSE 'unknown' END method, count(*) count, count(*) FILTER (WHERE status = 'Completed') orders
	FROM period_orders GROUP BY 1
), delivery_choices AS (
	SELECT context, count(DISTINCT visit_id) views FROM events WHERE kind = 'delivery_selected' GROUP BY context
), delivery_rows AS (
	SELECT label, COALESCE(d.count, 0) count, COALESCE(d.orders, 0) orders, COALESCE(c.views, 0) views
	FROM (VALUES ('store_courier','Курьер магазина'), ('europost','Отделение Европочты'),
		('europost_courier','Европочта до двери'), ('pickup','Самовывоз'), ('unknown','Не указан')) AS names(method,label)
	LEFT JOIN delivery_orders d ON d.method = names.method LEFT JOIN delivery_choices c ON c.context = names.method
	WHERE d.count IS NOT NULL OR c.views IS NOT NULL
), payment_rows AS (
	SELECT CASE WHEN payment_method = 'online' THEN 'Онлайн'
		WHEN payment_method IN ('cash', 'card') THEN 'При получении' ELSE 'Не указан' END label,
		count(*) count, count(*) FILTER (WHERE
			(payment_method = 'online' AND payment_status = 'Completed') OR
			(payment_method IN ('cash', 'card') AND status = 'Completed')) orders
	FROM period_orders GROUP BY 1
), discovery_rows AS (
	SELECT kind, context, count(*) count,
		count(DISTINCT visit_id) FILTER (WHERE EXISTS (
			SELECT 1 FROM analytics_event p WHERE p.visit_id = e.visit_id AND p.kind = 'product_view'
				AND p.occurred_at >= e.occurred_at AND p.occurred_at < e.occurred_at + interval '24 hours'
		)) orders
	FROM events e WHERE kind IN ('search_results', 'filter_used') GROUP BY kind, context
), discovery_labels AS (
	SELECT kind, CASE context WHEN 'empty' THEN 'Без результатов' WHEN 'found' THEN 'Есть результаты'
		WHEN 'brand' THEN 'Бренд' WHEN 'category' THEN 'Категория' WHEN 'price' THEN 'Цена' ELSE 'Другие фильтры' END label,
		count, orders
	FROM discovery_rows
), content_visits AS (
	SELECT visit_id, context, entity_id, min(occurred_at) first_seen,
		count(*) FILTER (WHERE kind = 'content_view') views, count(*) FILTER (WHERE kind = 'content_click') clicks
	FROM events WHERE kind IN ('content_view', 'content_click') GROUP BY visit_id, context, entity_id
), content_totals AS (
	SELECT c.context, c.entity_id, sum(views) views, sum(clicks) clicks,
		count(*) FILTER (WHERE EXISTS (SELECT 1 FROM analytics_event p
			WHERE p.visit_id = c.visit_id AND p.kind = 'product_view' AND p.occurred_at >= c.first_seen
				AND p.occurred_at < c.first_seen + interval '24 hours')) carts,
		count(*) FILTER (WHERE EXISTS (SELECT 1 FROM visit_orders o
			WHERE o.visit_id = c.visit_id AND o.created_at >= c.first_seen)) orders
	FROM content_visits c GROUP BY c.context, c.entity_id
), content_rows AS (
	SELECT COALESCE(a.title, pc.title, b.title, p.title,
		CASE c.context WHEN 'bundle_tab' THEN 'Вкладка «Наборы»' ELSE 'Удалённый материал' END) label,
		CASE c.context WHEN 'article' THEN 'Статья' WHEN 'banner' THEN 'Баннер' WHEN 'collection' THEN 'Подборка'
			WHEN 'bundle_tab' THEN 'Каталог' ELSE 'Ссылки на товары и наборы' END context,
		views, clicks, carts, orders
	FROM content_totals c LEFT JOIN article a ON c.context = 'article' AND a.id = c.entity_id
	LEFT JOIN product_collection pc ON c.context = 'collection' AND pc.id = c.entity_id
	LEFT JOIN banner b ON c.context = 'banner' AND b.id = c.entity_id
	LEFT JOIN product p ON c.context = 'bundle_product' AND p.id = c.entity_id
), campaigns AS (
	SELECT CASE source WHEN 'instagram' THEN 'Instagram' WHEN 'telegram' THEN 'Telegram'
		WHEN 'search' THEN 'Поиск' WHEN 'direct' THEN 'Прямой переход' WHEN 'referral' THEN 'Ссылка с другого сайта'
		WHEN 'campaign' THEN 'Размеченная ссылка' ELSE 'Другой источник' END label, campaign context,
		count(*) views, count(*) FILTER (WHERE EXISTS (SELECT 1 FROM visit_orders o WHERE o.visit_id = v.id)) orders
	FROM visits v GROUP BY source, campaign
), promotion_rows AS (
	SELECT COALESCE(p.title,'Удалённая акция') label, count(DISTINCT l.order_id) orders,
		sum(l.amount) "amountCents", sum(l.analytics_promotion_discount_cents) "discountCents"
	FROM lines l LEFT JOIN promotion p ON p.id = l.analytics_promotion_id
	WHERE l.analytics_promotion_id IS NOT NULL GROUP BY l.analytics_promotion_id, p.title
), promo_code_rows AS (
	SELECT COALESCE(p.code,'Удалённый промокод') label, count(*) orders, sum(o.sales_cents) "amountCents",
		sum(usage.discount) "discountCents"
	FROM completed o LEFT JOIN promo_code p ON p.id = o.promo_code_id
	LEFT JOIN LATERAL (
		SELECT sum(round(u.discount_amount::double precision * 100)::bigint) discount FROM promo_code_usage u
		WHERE u.order_id = o.id AND u.promo_code_id = o.promo_code_id
	) usage ON true
	WHERE o.promo_code_id IS NOT NULL GROUP BY o.promo_code_id, p.code
)
SELECT jsonb_build_object(
	'products', ARRAY(SELECT to_jsonb(p) - 'id' - 'brand_id' - 'is_bundle' FROM product_rows p
		WHERE NOT is_bundle ORDER BY units DESC, views DESC, label, id LIMIT 50),
	'bundles', ARRAY(SELECT to_jsonb(p) - 'id' - 'brand_id' - 'is_bundle' FROM product_rows p
		WHERE is_bundle ORDER BY units DESC, views DESC, label, id LIMIT 50),
	'brands', ARRAY(SELECT to_jsonb(b) FROM brand_rows b ORDER BY units DESC, views DESC, label LIMIT 50),
	'delivery', ARRAY(SELECT to_jsonb(d) FROM delivery_rows d ORDER BY count DESC, label),
	'payments', ARRAY(SELECT to_jsonb(p) FROM payment_rows p ORDER BY count DESC, label),
	'search', ARRAY(SELECT to_jsonb(d) - 'kind' FROM discovery_labels d WHERE kind = 'search_results' ORDER BY count DESC, label),
	'filters', ARRAY(SELECT to_jsonb(d) - 'kind' FROM discovery_labels d WHERE kind = 'filter_used' ORDER BY count DESC, label),
	'content', ARRAY(SELECT to_jsonb(c) FROM content_rows c ORDER BY clicks DESC, views DESC, context, label LIMIT 50),
	'campaigns', ARRAY(SELECT to_jsonb(c) FROM campaigns c ORDER BY views DESC, label, context LIMIT 50),
	'promotions', ARRAY(SELECT to_jsonb(p) FROM promotion_rows p ORDER BY orders DESC, label LIMIT 50),
	'promoCodes', ARRAY(SELECT to_jsonb(p) FROM promo_code_rows p ORDER BY orders DESC, label LIMIT 50)
)`
