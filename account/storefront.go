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

// RegionFromStorefront derives a lowercase 2-letter region code from a
// storefront header like "143441-1,29" or "143462".
func RegionFromStorefront(storefront string) string {
	s := strings.TrimSpace(storefront)
	if s == "" {
		return ""
	}
	if len(s) == 2 {
		return strings.ToLower(s)
	}
	num, _, _ := strings.Cut(s, "-")
	num, _, _ = strings.Cut(num, ",")
	if reg, ok := storefrontRegions[strings.TrimSpace(num)]; ok {
		return reg
	}
	return ""
}
