package iceberg

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	iceberggo "github.com/apache/iceberg-go"
	icebergtable "github.com/apache/iceberg-go/table"
	"github.com/bruin-data/ingestr/pkg/destination"
)

var _ destination.CDCResumeProvider = (*Destination)(nil)

// GetMaxCDCLSN returns the maximum _cdc_lsn value from the table for CDC
// resume. A missing table, a table without the column, or a table with no
// positions yields "" so the source takes a fresh snapshot.
func (d *Destination) GetMaxCDCLSN(ctx context.Context, table string) (string, error) {
	if d.catalog == nil {
		return "", errors.New("iceberg destination not connected")
	}
	ident, err := parseIdentifier(table)
	if err != nil {
		return "", err
	}
	exists, err := d.tableExists(ctx, ident)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", nil
	}

	tbl, err := d.catalog.LoadTable(ctx, ident)
	if err != nil {
		if isMissingTableOrNamespace(err) {
			return "", nil
		}
		return "", fmt.Errorf("iceberg: failed to load table %s: %w", table, err)
	}
	maxLSN, err := maxCDCLSN(ctx, tbl)
	if err != nil {
		return "", fmt.Errorf("iceberg: failed to read CDC cursor for %s: %w", table, err)
	}
	return maxLSN, nil
}

// maxCDCLSN scans only the _cdc_lsn column of the live rows and returns its
// byte-order maximum, matching MAX() on string columns in SQL destinations.
func maxCDCLSN(ctx context.Context, tbl *icebergtable.Table) (string, error) {
	if tbl.CurrentSnapshot() == nil {
		return "", nil
	}
	field, ok := tbl.Schema().FindFieldByName(destination.CDCLSNColumn)
	if !ok {
		field, ok = tbl.Schema().FindFieldByNameCaseInsensitive(destination.CDCLSNColumn)
	}
	if !ok {
		// A table loaded without CDC holds no position.
		return "", nil
	}
	if !field.Type.Equals(iceberggo.PrimitiveTypes.String) {
		// Treating this as "no position" would silently re-snapshot over
		// existing CDC data, so fail instead.
		return "", fmt.Errorf("column %q has type %s, expected string", field.Name, field.Type)
	}

	_, itr, err := tbl.Scan(
		icebergtable.WithSelectedFields(field.Name),
		icebergtable.WithRowFilter(iceberggo.NotNull(iceberggo.Reference(field.Name))),
	).ToArrowRecords(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to scan table: %w", err)
	}

	var maxLSN string
	for batch, err := range itr {
		if err != nil {
			return "", fmt.Errorf("failed to read table rows: %w", err)
		}
		indices := batch.Schema().FieldIndices(field.Name)
		if len(indices) == 0 {
			batch.Release()
			return "", fmt.Errorf("scan did not return column %q", field.Name)
		}
		col, ok := batch.Column(indices[0]).(interface {
			arrow.Array
			Value(int) string
		})
		if !ok {
			batch.Release()
			return "", fmt.Errorf("column %q has unexpected Arrow type %s", field.Name, batch.Column(indices[0]).DataType())
		}
		for i := range col.Len() {
			if col.IsNull(i) {
				continue
			}
			if v := col.Value(i); v > maxLSN {
				// Clone: the Arrow buffer is freed on Release.
				maxLSN = strings.Clone(v)
			}
		}
		batch.Release()
	}
	return maxLSN, nil
}
