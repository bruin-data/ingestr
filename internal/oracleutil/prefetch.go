package oracleutil

import (
	"net/url"
	"strconv"
	"strings"
)

// DefaultPrefetchRows replaces go-ora's 25-row fetch size, which made bulk
// reads round-trip bound.
const DefaultPrefetchRows = 5000

// WithDefaultPrefetch sets PREFETCH_ROWS on a go-ora connection string unless
// the user already chose one.
func WithDefaultPrefetch(connStr string) string {
	u, err := url.Parse(connStr)
	if err != nil {
		return connStr
	}
	query := u.Query()
	for key := range query {
		if strings.EqualFold(key, "PREFETCH_ROWS") {
			return connStr
		}
	}
	query.Set("PREFETCH_ROWS", strconv.Itoa(DefaultPrefetchRows))
	u.RawQuery = query.Encode()
	return u.String()
}

// WithOption sets a go-ora connection string option, replacing any value the
// URI already has for it.
func WithOption(connStr, key, value string) string {
	u, err := url.Parse(connStr)
	if err != nil {
		return connStr
	}
	query := u.Query()
	for k := range query {
		if strings.EqualFold(k, key) {
			query.Del(k)
		}
	}
	query.Set(key, value)
	u.RawQuery = query.Encode()
	return u.String()
}
