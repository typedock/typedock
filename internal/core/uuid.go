package core

import (
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/google/uuid"
)

const SQLDateTimeFormat = "2006-01-02 15:04:05"

// NewID generates a time-ordered UUIDv7 string compatible with TypeDock's typedock_uuid7().
func NewID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}

// NowUTC returns the current UTC timestamp formatted for TypeDock's datetime columns.
func NowUTC() string {
	return time.Now().UTC().Format(SQLDateTimeFormat)
}

// FormatTime formats a time.Time in UTC SQL datetime format.
func FormatTime(t time.Time) string {
	return t.UTC().Format(SQLDateTimeFormat)
}

// ParseTime parses a TypeDock SQL datetime or RFC3339 timestamp.
func ParseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(SQLDateTimeFormat, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02T15:04:05", s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02T15:04", s); err == nil {
		return t.UTC(), nil
	}
	return time.Parse("2006-01-02", s)
}

// NormalizeUTCTimestamp converts any supported timestamp (including RFC3339 with timezone offsets)
// into TypeDock's canonical UTC SQLDateTimeFormat so chronological string comparisons are consistent.
func NormalizeUTCTimestamp(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if t, err := ParseTime(s); err == nil {
		return FormatTime(t)
	}
	return s
}

// LoadLocation returns the IANA *time.Location for tzName, falling back to time.UTC.
func LoadLocation(tzName string) *time.Location {
	tzName = strings.TrimSpace(tzName)
	if tzName == "" || strings.EqualFold(tzName, "UTC") {
		return time.UTC
	}
	if loc, err := time.LoadLocation(tzName); err == nil {
		return loc
	}
	return time.UTC
}

// UTCToLocalInput converts a UTC SQL datetime string into "2006-01-02T15:04" in tzName for HTML datetime-local inputs.
func UTCToLocalInput(utcStr, tzName string) string {
	utcStr = strings.TrimSpace(utcStr)
	if utcStr == "" {
		return ""
	}
	t, err := ParseTime(utcStr)
	if err != nil {
		if len(utcStr) >= 16 {
			return strings.Replace(utcStr[:16], " ", "T", 1)
		}
		return ""
	}
	return t.In(LoadLocation(tzName)).Format("2006-01-02T15:04")
}

// LocalInputToUTC parses an HTML datetime-local value (interpreted in tzName) and returns UTC SQLDateTimeFormat.
func LocalInputToUTC(localStr, tzName string) string {
	localStr = strings.TrimSpace(localStr)
	if localStr == "" {
		return ""
	}
	loc := LoadLocation(tzName)
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04", SQLDateTimeFormat, "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, localStr, loc); err == nil {
			return t.UTC().Format(SQLDateTimeFormat)
		}
	}
	if t, err := ParseTime(localStr); err == nil {
		return t.UTC().Format(SQLDateTimeFormat)
	}
	return localStr
}

// FormatInZone formats a UTC SQL datetime string in tzName as "2006-01-02 15:04".
func FormatInZone(utcStr, tzName string) string {
	utcStr = strings.TrimSpace(utcStr)
	if utcStr == "" {
		return ""
	}
	t, err := ParseTime(utcStr)
	if err != nil {
		return utcStr
	}
	return t.In(LoadLocation(tzName)).Format("2006-01-02 15:04")
}
