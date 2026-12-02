package main

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"regexp"
)

type bannerTypography map[string]bannerTextStyle

type bannerTextStyle struct {
	Color      *string  `json:"color,omitempty"`
	Weight     *float64 `json:"weight,omitempty"`
	Italic     *bool    `json:"italic,omitempty"`
	LineHeight *float64 `json:"lineHeight,omitempty"`
}

var bannerTextColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

func parseBannerTypography(raw jsontext.Value) (bannerTypography, error) {
	const invalidTypography = invalidBanner("Некорректное оформление текста баннера")
	var parts map[string]map[string]jsontext.Value
	if jsonv2.Unmarshal(raw, &parts) != nil || parts == nil {
		return nil, invalidTypography
	}
	for part, style := range parts {
		if (part != "title" && part != "subtitle" && part != "button") || style == nil {
			return nil, invalidTypography
		}
		for _, value := range style {
			if value.Kind() == 'n' {
				return nil, invalidTypography
			}
		}
	}

	var typography bannerTypography
	if jsonv2.Unmarshal(raw, &typography, jsonv2.RejectUnknownMembers(true)) != nil {
		return nil, invalidTypography
	}
	for _, style := range typography {
		if style.Color != nil && !bannerTextColor.MatchString(*style.Color) {
			return nil, invalidTypography
		}
		if style.Weight != nil && *style.Weight != 400 && *style.Weight != 600 && *style.Weight != 700 {
			return nil, invalidTypography
		}
		if style.LineHeight != nil && (*style.LineHeight < 1.1 || *style.LineHeight > 1.8) {
			return nil, invalidTypography
		}
	}
	return typography, nil
}
