package source

import "time"

// DeleteScope limits a delete+insert to the entities (such as apps) present in
// the loaded rows, so that loading one of them into a shared table leaves the
// rows of the others alone. Destinations match the target against staging.
type DeleteScope struct {
	// Columns identify the entity. A row is deleted only if a loaded row has
	// the same non-null values.
	Columns []string
	// FallbackColumns identify the entity on rows written before Columns[0]
	// existed, where it is NULL. Without them those rows are never deleted.
	FallbackColumns []string
}

// DeleteScopedTable is implemented by tables whose delete+insert must not
// delete more than a DeleteScope. If the scope can't be applied, the table is
// merged on its primary keys instead.
type DeleteScopedTable interface {
	DeleteScope() *DeleteScope
}

func DeleteScopeOf(table SourceTable) *DeleteScope {
	if scoped, ok := table.(DeleteScopedTable); ok {
		return scoped.DeleteScope()
	}
	return nil
}

// WidenToWholeDays moves the bounds, in place, to the start and end of their
// days. Sources whose API returns whole days call it on the shared interval in
// ReadOptions, so that delete+insert deletes every row they return.
func WidenToWholeDays(start, end *time.Time) {
	if start != nil {
		*start = time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, start.Location())
	}
	if end != nil {
		*end = time.Date(end.Year(), end.Month(), end.Day(), 23, 59, 59, 999999000, end.Location())
	}
}
