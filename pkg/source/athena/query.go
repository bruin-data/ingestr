package athena

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/athena"
	"github.com/aws/aws-sdk-go-v2/service/athena/types"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

func filterColumns(columns []schema.Column, excludeColumns []string) []schema.Column {
	if len(excludeColumns) == 0 {
		return columns
	}

	exclude := make(map[string]bool, len(excludeColumns))
	for _, c := range excludeColumns {
		exclude[strings.ToLower(c)] = true
	}

	filtered := make([]schema.Column, 0, len(columns))
	for _, col := range columns {
		if !exclude[strings.ToLower(col.Name)] {
			filtered = append(filtered, col)
		}
	}
	return filtered
}

func buildArrowSchema(columns []schema.Column) *arrow.Schema {
	fields := make([]arrow.Field, len(columns))
	for i, col := range columns {
		fields[i] = arrow.Field{
			Name:     col.Name,
			Type:     schema.DataTypeToArrowType(col),
			Nullable: col.Nullable,
		}
	}
	return arrow.NewSchema(fields, nil)
}

func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func quoteQualifiedTable(database, table string) string {
	return quoteIdent(database) + "." + quoteIdent(table)
}

func buildSelectQuery(database, table string, columns []schema.Column, selectExprs map[string]string, incrementalType schema.DataType, opts source.ReadOptions) string {
	colNames := make([]string, len(columns))
	for i, col := range columns {
		colNames[i] = quoteIdent(col.Name)
		if expr, ok := selectExprs[col.Name]; ok {
			colNames[i] = expr
		}
	}

	query := fmt.Sprintf("SELECT %s FROM %s", strings.Join(colNames, ", "), quoteQualifiedTable(database, table))

	var conditions []string
	if opts.IncrementalKey != "" {
		if opts.IntervalStart != nil {
			conditions = append(conditions, fmt.Sprintf("%s >= %s", quoteIdent(opts.IncrementalKey), formatIncrementalLiteral(incrementalType, *opts.IntervalStart)))
		}
		if opts.IntervalEnd != nil {
			conditions = append(conditions, fmt.Sprintf("%s <= %s", quoteIdent(opts.IncrementalKey), formatIncrementalLiteral(incrementalType, *opts.IntervalEnd)))
		}
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	if opts.Limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", opts.Limit)
	}
	return query
}

// jsonUnsafeTypeRe matches the table column types Athena cannot cast to JSON. Row field names
// are always followed by a space and their type, so they never match.
var (
	jsonUnsafeTypeRe = regexp.MustCompile(`\b(varbinary|binary|char|time|zone|uuid)(\s*[(),<>]| with|$)`)
	complexTypeRe    = regexp.MustCompile(`^(array|row|map|struct)\b`)
)

// arraySelectExpr returns the expression that reads an array column as JSON, since array text
// is ambiguous ('null' vs NULL, commas in strings). It returns false when Athena cannot cast it.
func arraySelectExpr(name, athenaType string) (string, bool) {
	m := arrayRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(athenaType)))
	if m == nil {
		return "", false
	}
	inner := strings.TrimSpace(m[1] + m[2])
	expr := quoteIdent(name)
	switch {
	case !jsonUnsafeTypeRe.MatchString(inner):
	case inner == "varbinary" || inner == "binary":
		expr = fmt.Sprintf("transform(%s, x -> '0x' || to_hex(x))", expr)
	case complexTypeRe.MatchString(inner):
		return "", false
	default:
		expr = fmt.Sprintf("CAST(%s AS array(varchar))", expr)
	}
	return fmt.Sprintf("json_format(CAST(%s AS JSON)) AS %s", expr, quoteIdent(name)), true
}

func incrementalKeyType(columns []schema.Column, name string) schema.DataType {
	for _, col := range columns {
		if strings.EqualFold(col.Name, name) {
			return col.DataType
		}
	}
	return schema.TypeString
}

// Athena (Trino) does not coerce varchar to timestamp/date, so typed columns need typed literals.
func formatIncrementalLiteral(dt schema.DataType, t time.Time) string {
	switch dt {
	case schema.TypeDate:
		return fmt.Sprintf("DATE '%s'", t.Format("2006-01-02"))
	case schema.TypeTimestamp:
		return fmt.Sprintf("TIMESTAMP '%s'", t.Format("2006-01-02 15:04:05.000000"))
	case schema.TypeTimestampTZ:
		return fmt.Sprintf("TIMESTAMP '%s UTC'", t.UTC().Format("2006-01-02 15:04:05.000000"))
	default:
		return fmt.Sprintf("'%s'", t.Format("2006-01-02 15:04:05"))
	}
}

func (s *AthenaSource) queryAll(ctx context.Context, query, database string) ([]string, [][]string, error) {
	execID, err := s.startQuery(ctx, query, database)
	if err != nil {
		return nil, nil, err
	}
	if err := s.waitForQuery(ctx, execID); err != nil {
		return nil, nil, err
	}

	var (
		nextToken  *string
		colNames   []string
		allRows    [][]string
		skipHeader = true
	)

	for {
		out, err := s.client.GetQueryResults(ctx, &athena.GetQueryResultsInput{
			QueryExecutionId: aws.String(execID),
			NextToken:        nextToken,
			MaxResults:       aws.Int32(1000),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get query results: %w", err)
		}
		if out.ResultSet != nil && out.ResultSet.ResultSetMetadata != nil && len(colNames) == 0 {
			for _, c := range out.ResultSet.ResultSetMetadata.ColumnInfo {
				if c.Name != nil {
					colNames = append(colNames, *c.Name)
				}
			}
		}

		if out.ResultSet != nil {
			for i, row := range out.ResultSet.Rows {
				if skipHeader && i == 0 {
					continue
				}
				values := make([]string, len(row.Data))
				for j, d := range row.Data {
					if d.VarCharValue != nil {
						values[j] = *d.VarCharValue
					}
				}
				allRows = append(allRows, values)
			}
		}

		skipHeader = false
		if out.NextToken == nil || *out.NextToken == "" {
			break
		}
		nextToken = out.NextToken
	}

	return colNames, allRows, nil
}

func (s *AthenaSource) streamQuery(
	ctx context.Context,
	query string,
	database string,
	arrowSchema *arrow.Schema,
	columns []schema.Column,
	batchSize int,
	maxBatchBytes int64,
	out chan<- source.RecordBatchResult,
) error {
	execID, err := s.startQuery(ctx, query, database)
	if err != nil {
		return err
	}
	if err := s.waitForQuery(ctx, execID); err != nil {
		return err
	}
	return s.streamQueryFromExecID(ctx, execID, arrowSchema, columns, batchSize, maxBatchBytes, out)
}

func (s *AthenaSource) streamQueryFromExecID(
	ctx context.Context,
	execID string,
	arrowSchema *arrow.Schema,
	columns []schema.Column,
	batchSize int,
	maxBatchBytes int64,
	out chan<- source.RecordBatchResult,
) error {
	mem := memory.NewGoAllocator()

	newBuilders := func() []array.Builder {
		builders := make([]array.Builder, len(columns))
		for i, field := range arrowSchema.Fields() {
			builders[i] = array.NewBuilder(mem, field.Type)
		}
		return builders
	}

	flush := func(builders []array.Builder, rowCount int64) {
		if rowCount == 0 {
			for _, b := range builders {
				b.Release()
			}
			return
		}

		arrays := make([]arrow.Array, len(builders))
		for i, b := range builders {
			arrays[i] = b.NewArray()
		}
		record := array.NewRecordBatch(arrowSchema, arrays, rowCount)
		for _, arr := range arrays {
			arr.Release()
		}
		for _, b := range builders {
			b.Release()
		}
		out <- source.RecordBatchResult{Batch: record}
	}

	var (
		nextToken  *string
		skipHeader = true
		builders   = newBuilders()
		rowCount   int64
		accBytes   int64
	)

	for {
		resp, err := s.client.GetQueryResults(ctx, &athena.GetQueryResultsInput{
			QueryExecutionId: aws.String(execID),
			NextToken:        nextToken,
			MaxResults:       aws.Int32(1000),
		})
		if err != nil {
			for _, b := range builders {
				b.Release()
			}
			return fmt.Errorf("failed to get query results: %w", err)
		}

		if resp.ResultSet != nil {
			for i, row := range resp.ResultSet.Rows {
				if skipHeader && i == 0 {
					continue
				}
				if len(row.Data) < len(columns) {
					// pad short rows
					padded := make([]types.Datum, len(columns))
					copy(padded, row.Data)
					row.Data = padded
				}

				for colIdx := range columns {
					var strPtr *string
					if colIdx < len(row.Data) {
						d := row.Data[colIdx]
						strPtr = d.VarCharValue
					}

					if err := appendFromString(builders[colIdx], strPtr, columns[colIdx]); err != nil {
						for _, b := range builders {
							b.Release()
						}
						return fmt.Errorf("failed to append value for column %s: %w", columns[colIdx].Name, err)
					}
					if maxBatchBytes > 0 && strPtr != nil {
						accBytes += int64(len(*strPtr))
					}
				}
				rowCount++

				if (batchSize > 0 && rowCount >= int64(batchSize)) || (maxBatchBytes > 0 && accBytes >= maxBatchBytes) {
					flush(builders, rowCount)
					builders = newBuilders()
					rowCount = 0
					accBytes = 0
				}
			}
		}

		skipHeader = false
		if resp.NextToken == nil || *resp.NextToken == "" {
			break
		}
		nextToken = resp.NextToken
	}

	flush(builders, rowCount)
	return nil
}

func appendFromString(builder array.Builder, val *string, col schema.Column) error {
	if val == nil {
		builder.AppendNull()
		return nil
	}

	// A missing value is the only NULL, so text is kept exactly as returned.
	switch b := builder.(type) {
	case *array.StringBuilder:
		b.Append(*val)
		return nil
	case *array.ExtensionBuilder:
		if storage, ok := b.StorageBuilder().(*array.StringBuilder); ok {
			storage.Append(*val)
			return nil
		}
	}

	s := strings.TrimSpace(*val)
	if s == "" || strings.EqualFold(s, "null") {
		builder.AppendNull()
		return nil
	}

	switch b := builder.(type) {
	case *array.BooleanBuilder:
		switch strings.ToLower(s) {
		case "true", "1":
			b.Append(true)
		case "false", "0":
			b.Append(false)
		default:
			b.AppendNull()
		}
	case *array.Int16Builder:
		i, err := strconv.ParseInt(s, 10, 16)
		if err != nil {
			b.AppendNull()
		} else {
			b.Append(int16(i))
		}
	case *array.Int32Builder:
		i, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			b.AppendNull()
		} else {
			b.Append(int32(i))
		}
	case *array.Int64Builder:
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			b.AppendNull()
		} else {
			b.Append(i)
		}
	case *array.Float32Builder:
		f, err := strconv.ParseFloat(s, 32)
		if err != nil {
			b.AppendNull()
		} else {
			b.Append(float32(f))
		}
	case *array.Float64Builder:
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			b.AppendNull()
		} else {
			b.Append(f)
		}
	case *array.BinaryBuilder:
		if strings.HasPrefix(s, "0x") {
			raw, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(raw)
			}
		} else {
			b.Append([]byte(s))
		}
	case *array.Date32Builder:
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			b.AppendNull()
		} else {
			b.Append(arrow.Date32FromTime(t))
		}
	case *array.Time64Builder:
		t, err := parseTimeOfDay(s)
		if err != nil {
			b.AppendNull()
		} else {
			micros := int64(t.Hour())*3600000000 + int64(t.Minute())*60000000 + int64(t.Second())*1000000 + int64(t.Nanosecond())/1000
			b.Append(arrow.Time64(micros))
		}
	case *array.TimestampBuilder:
		t, err := parseTimestamp(s)
		if err != nil {
			b.AppendNull()
		} else {
			b.Append(arrow.Timestamp(t.UnixMicro()))
		}
	case *array.Decimal128Builder:
		p := int32(col.Precision)
		if p == 0 {
			p = 38
		}
		dec, err := decimal128.FromString(s, p, int32(col.Scale))
		if err != nil {
			// best-effort: scale manually for high precision values
			bf := new(big.Float)
			if _, ok := bf.SetString(s); ok {
				scale := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(col.Scale)), nil))
				bf.Mul(bf, scale)
				bi, _ := bf.Int(nil)
				b.Append(decimal128.FromBigInt(bi))
			} else {
				b.AppendNull()
			}
		} else {
			b.Append(dec)
		}
	case *array.ListBuilder:
		var elems []json.RawMessage
		if err := json.Unmarshal([]byte(s), &elems); err != nil {
			return fmt.Errorf("invalid JSON array %q: %w", s, err)
		}
		b.Append(true)
		vb := b.ValueBuilder()
		elemCol := schema.Column{DataType: col.ArrayType, Precision: col.Precision, Scale: col.Scale}
		for _, raw := range elems {
			text := jsonElementText(raw)
			if elemCol.DataType == schema.TypeJSON && text != nil {
				// JSON elements keep their JSON form, so "123" stays a string.
				json := string(raw)
				text = &json
			}
			if err := appendFromString(vb, text, elemCol); err != nil {
				return err
			}
		}
	default:
		builder.AppendNull()
	}

	return nil
}

func parseTimeOfDay(s string) (time.Time, error) {
	layouts := []string{
		"15:04:05.999999999",
		"15:04:05.999999",
		"15:04:05",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("invalid time")
}

func parseTimestamp(s string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}

	// timestamp with time zone ends with a zone name or offset: "... UTC", "... Europe/Istanbul", "... +03:00".
	i := strings.LastIndexByte(s, ' ')
	if i < 0 {
		return time.Time{}, errors.New("invalid timestamp")
	}
	local, zone := s[:i], s[i+1:]
	loc, err := time.LoadLocation(zone)
	if err != nil {
		offset, perr := time.Parse("-07:00", zone)
		if perr != nil {
			return time.Time{}, fmt.Errorf("invalid timestamp zone %q: %w", zone, err)
		}
		loc = offset.Location()
	}
	for _, l := range layouts[1:] {
		if t, err := time.ParseInLocation(l, local, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("invalid timestamp")
}

// jsonElementText returns a JSON array element as the text appendFromString parses: strings unquoted,
// other values as raw JSON, and JSON null as a missing value.
func jsonElementText(raw json.RawMessage) *string {
	if string(raw) == "null" {
		return nil
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		text = string(raw)
	}
	return &text
}
