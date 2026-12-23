package source

// ColumnOverrider is an optional capability for sources that apply --columns
// while reading, so values are not first squeezed into the default type. The
// pipeline calls SetColumnOverrides once, before any table is resolved.
type ColumnOverrider interface {
	SetColumnOverrides(columns, schemaNaming string) error
	// ChecksQueryDecimal reports whether a column of the custom query being read
	// is a decimal whose later casts must report rounding. It is valid once the
	// query's columns are known.
	ChecksQueryDecimal(column string) bool
}
