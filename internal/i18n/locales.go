package i18n

// PublicLocalePreset is a curated language choice for public site content.
type PublicLocalePreset struct {
	Code  string
	Name  string
	Label string
}

// CommonPublicLocales lists widely used BCP 47 content languages for settings
// dropdowns and installer presets. Any valid BCP 47 code (<= 10 chars) is also
// accepted as a custom public language.
var CommonPublicLocales = []PublicLocalePreset{
	{Code: "en", Name: "English", Label: "English (en)"},
	{Code: "ja", Name: "日本語", Label: "日本語 (ja)"},
	{Code: "zh-cn", Name: "简体中文", Label: "简体中文 (zh-cn)"},
	{Code: "zh-tw", Name: "繁體中文", Label: "繁體中文 (zh-tw)"},
	{Code: "ko", Name: "한국어", Label: "한국어 (ko)"},
	{Code: "es", Name: "Español", Label: "Español (es)"},
	{Code: "fr", Name: "Français", Label: "Français (fr)"},
	{Code: "de", Name: "Deutsch", Label: "Deutsch (de)"},
	{Code: "pt", Name: "Português", Label: "Português (pt)"},
	{Code: "pt-br", Name: "Português (Brasil)", Label: "Português (Brasil) (pt-br)"},
	{Code: "it", Name: "Italiano", Label: "Italiano (it)"},
	{Code: "nl", Name: "Nederlands", Label: "Nederlands (nl)"},
	{Code: "pl", Name: "Polski", Label: "Polski (pl)"},
	{Code: "ru", Name: "Русский", Label: "Русский (ru)"},
	{Code: "uk", Name: "Українська", Label: "Українська (uk)"},
	{Code: "tr", Name: "Türkçe", Label: "Türkçe (tr)"},
	{Code: "ar", Name: "العربية", Label: "العربية (ar)"},
	{Code: "he", Name: "עברית", Label: "עברית (he)"},
	{Code: "hi", Name: "हिन्दी", Label: "हिन्दी (hi)"},
	{Code: "id", Name: "Bahasa Indonesia", Label: "Bahasa Indonesia (id)"},
	{Code: "vi", Name: "Tiếng Việt", Label: "Tiếng Việt (vi)"},
	{Code: "th", Name: "ภาษาไทย", Label: "ภาษาไทย (th)"},
	{Code: "sv", Name: "Svenska", Label: "Svenska (sv)"},
	{Code: "da", Name: "Dansk", Label: "Dansk (da)"},
	{Code: "nb", Name: "Norsk bokmål", Label: "Norsk bokmål (nb)"},
	{Code: "fi", Name: "Suomi", Label: "Suomi (fi)"},
	{Code: "cs", Name: "Čeština", Label: "Čeština (cs)"},
	{Code: "el", Name: "Ελληνικά", Label: "Ελληνικά (el)"},
	{Code: "ro", Name: "Română", Label: "Română (ro)"},
	{Code: "hu", Name: "Magyar", Label: "Magyar (hu)"},
}

// LocaleDisplayName returns the curated native display name for code, or code
// itself when not in CommonPublicLocales.
func LocaleDisplayName(code string) string {
	norm := Normalize(code)
	for _, preset := range CommonPublicLocales {
		if preset.Code == norm {
			return preset.Name
		}
	}
	if norm != "" {
		return norm
	}
	return code
}

// IsCommonPublicLocale reports whether code is listed in CommonPublicLocales.
func IsCommonPublicLocale(code string) bool {
	norm := Normalize(code)
	for _, preset := range CommonPublicLocales {
		if preset.Code == norm {
			return true
		}
	}
	return false
}
