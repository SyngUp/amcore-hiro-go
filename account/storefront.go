package account

import "strings"

// storefrontRegions maps Apple numeric storefront IDs to ISO 3166-1 alpha-2 lowercase region codes.
var storefrontRegions = map[string]string{
	"143441": "us",
	"143442": "fr",
	"143443": "de",
	"143444": "gb",
	"143445": "at",
	"143446": "be",
	"143447": "fi",
	"143448": "gr",
	"143449": "ie",
	"143450": "it",
	"143451": "lu",
	"143452": "nl",
	"143453": "pt",
	"143454": "es",
	"143455": "ca",
	"143456": "se",
	"143457": "no",
	"143458": "dk",
	"143459": "ch",
	"143460": "au",
	"143461": "nz",
	"143462": "jp",
	"143463": "hk",
	"143464": "sg",
	"143465": "cn",
	"143466": "kr",
	"143467": "in",
	"143468": "mx",
	"143469": "ru",
	"143470": "tw",
	"143471": "vn",
	"143472": "za",
	"143473": "my",
	"143474": "ph",
	"143475": "th",
	"143476": "id",
	"143478": "pl",
	"143479": "sa",
	"143480": "tr",
	"143481": "ae",
	"143482": "hu",
	"143483": "cl",
	"143484": "cz",
	"143485": "pe",
	"143486": "pk",
	"143487": "ro",
	"143489": "il",
	"143491": "ua",
	"143492": "ar",
	"143493": "co",
	"143494": "hr",
	"143497": "sk",
	"143503": "br",
	"143505": "eg",
	"143506": "ng",
	"143507": "ke",
	"143515": "mo",
}

type regionInfo struct {
	locale   string
	timeZone string
}

var storefrontRegionMap = map[string]regionInfo{
	"us": {locale: "en_US", timeZone: "America/New_York"},
	"gb": {locale: "en_GB", timeZone: "Europe/London"},
	"cn": {locale: "zh_CN", timeZone: "Asia/Shanghai"},
	"jp": {locale: "ja_JP", timeZone: "Asia/Tokyo"},
	"hk": {locale: "zh_HK", timeZone: "Asia/Hong_Kong"},
	"tw": {locale: "zh_TW", timeZone: "Asia/Taipei"},
	"kr": {locale: "ko_KR", timeZone: "Asia/Seoul"},
	"de": {locale: "de_DE", timeZone: "Europe/Berlin"},
	"fr": {locale: "fr_FR", timeZone: "Europe/Paris"},
	"au": {locale: "en_AU", timeZone: "Australia/Sydney"},
	"ca": {locale: "en_CA", timeZone: "America/Toronto"},
	"it": {locale: "it_IT", timeZone: "Europe/Rome"},
	"es": {locale: "es_ES", timeZone: "Europe/Madrid"},
	"nl": {locale: "nl_NL", timeZone: "Europe/Amsterdam"},
	"br": {locale: "pt_BR", timeZone: "America/Sao_Paulo"},
	"mx": {locale: "es_MX", timeZone: "America/Mexico_City"},
	"in": {locale: "en_IN", timeZone: "Asia/Kolkata"},
	"sg": {locale: "en_SG", timeZone: "Asia/Singapore"},
	"nz": {locale: "en_NZ", timeZone: "Pacific/Auckland"},
	"se": {locale: "sv_SE", timeZone: "Europe/Stockholm"},
	"no": {locale: "nb_NO", timeZone: "Europe/Oslo"},
	"dk": {locale: "da_DK", timeZone: "Europe/Copenhagen"},
	"fi": {locale: "fi_FI", timeZone: "Europe/Helsinki"},
	"at": {locale: "de_AT", timeZone: "Europe/Vienna"},
	"ch": {locale: "de_CH", timeZone: "Europe/Zurich"},
	"be": {locale: "nl_BE", timeZone: "Europe/Brussels"},
	"ie": {locale: "en_IE", timeZone: "Europe/Dublin"},
	"pt": {locale: "pt_PT", timeZone: "Europe/Lisbon"},
	"gr": {locale: "el_GR", timeZone: "Europe/Athens"},
	"lu": {locale: "fr_LU", timeZone: "Europe/Luxembourg"},
}

// RegionFromStorefront derives a lowercase 2-letter region code from a
// storefront header like "143441-1,29" or "143462".
func RegionFromStorefront(storefront string) string {
	s := strings.TrimSpace(storefront)
	if s == "" {
		return ""
	}
	if len(s) == 2 && isASCIIAlpha(s) {
		return strings.ToLower(s)
	}
	num, _, _ := strings.Cut(s, "-")
	num, _, _ = strings.Cut(num, ",")
	num = strings.TrimSpace(num)
	if reg, ok := storefrontRegions[num]; ok {
		return reg
	}
	if len(num) == 2 && isASCIIAlpha(num) {
		return strings.ToLower(num)
	}
	return ""
}

func isASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return len(s) > 0
}

// StorefrontRegion returns the (locale, IANA timeZone) pair matching storefront
// (e.g. "143462-1,29" -> "ja_JP", "Asia/Tokyo"), falling back to ("en_US", "America/New_York").
func StorefrontRegion(storefront string) (locale, timeZone string) {
	country := RegionFromStorefront(storefront)
	if info, ok := storefrontRegionMap[country]; ok {
		return info.locale, info.timeZone
	}
	def := storefrontRegionMap["us"]
	return def.locale, def.timeZone
}
