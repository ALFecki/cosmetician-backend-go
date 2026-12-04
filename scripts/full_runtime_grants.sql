GRANT USAGE ON SCHEMA public TO :"go_role";
GRANT SELECT ON
    public.banner, public.brand, public.category, public.country,
    public.product_scope, public.product_type, public.product, public.product_variant,
    public.product_category, public.product_country, public.product_product_scope,
    public.product_variant_price_history, public.product_promo_code,
    public.person, public."order", public.order_product, public.cart_add_operation,
    public.promotion, public.product_promotion, public.promo_code, public.promo_code_usage
    TO :"go_role";
GRANT INSERT, UPDATE, DELETE ON
    public.banner, public.brand, public.category, public.country,
    public.product_scope, public.product_type, public.product, public.product_variant,
    public.person, public.promotion, public.promo_code
    TO :"go_role";
GRANT INSERT, DELETE ON
    public.product_category, public.product_country, public.product_product_scope,
    public.order_product, public.product_promotion
    TO :"go_role";
GRANT INSERT, UPDATE ON
    public.product_variant_price_history, public.promo_code_usage, public."order"
    TO :"go_role";
GRANT INSERT ON public.cart_add_operation TO :"go_role";
SELECT to_regclass('public.product_collection') IS NOT NULL AS collection_grants \gset
\if :collection_grants
GRANT SELECT, INSERT, UPDATE ON public.product_collection TO :"go_role";
\endif
SELECT EXISTS (
    SELECT FROM information_schema.columns
    WHERE table_schema = 'public' AND table_name = 'order_product' AND column_name = 'bundle_items'
) AS bundle_snapshot_grants \gset
\if :bundle_snapshot_grants
GRANT UPDATE (bundle_items) ON public.order_product TO :"go_role";
\endif
SELECT to_regclass('public.analytics_event') IS NOT NULL AS analytics_grants \gset
\if :analytics_grants
GRANT SELECT, INSERT, DELETE ON public.analytics_event TO :"go_role";
\endif
