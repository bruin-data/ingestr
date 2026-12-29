package adbc

import (
	"context"
	"database/sql/driver"
	"fmt"
	"io"
	"reflect"

	"github.com/apache/arrow-adbc/go/adbc"
	"github.com/apache/arrow-adbc/go/adbc/sqldriver"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/array/arreflect"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
)

// nullSafeDriver is sqldriver, except that queries keep the NULLs inside lists
// and maps, and the scale of decimals inside nested values. sqldriver converts
// those to Go slices and maps of plain values, which turns each NULL into a zero
// value and each decimal into its unscaled integer, so nullSafeRows puts them
// back from the Arrow batch the row came from.
type nullSafeDriver struct{ sqldriver.Driver }

func newNullSafeDriver(d adbc.Driver) nullSafeDriver {
	return nullSafeDriver{sqldriver.Driver{Driver: trackedDriver{d}}}
}

func (d nullSafeDriver) Open(name string) (driver.Conn, error) {
	connector, err := d.OpenConnector(name)
	if err != nil {
		return nil, err
	}
	return connector.Connect(context.Background())
}

func (d nullSafeDriver) OpenConnector(name string) (driver.Connector, error) {
	connector, err := d.Driver.OpenConnector(name)
	if err != nil {
		return nil, err
	}
	return nullSafeConnector{connector}, nil
}

type nullSafeConnector struct{ driver.Connector }

func (c nullSafeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return nullSafeConn{conn.(sqlConn)}, nil
}

// Close closes the database, which sql.DB does only for an io.Closer.
func (c nullSafeConnector) Close() error {
	if closer, ok := c.Connector.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

type sqlConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.QueryerContext
}

type nullSafeConn struct{ sqlConn }

func (c nullSafeConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	var reader *trackedReader
	rows, err := c.sqlConn.QueryContext(context.WithValue(ctx, trackedReaderKey{}, &reader), query, args)
	if err != nil || reader == nil {
		return rows, err
	}
	return &nullSafeRows{sqlRows: rows.(sqlRows), reader: reader}, nil
}

type sqlRows interface {
	driver.Rows
	driver.RowsColumnTypeDatabaseTypeName
	driver.RowsColumnTypeNullable
	driver.RowsColumnTypePrecisionScale
	driver.RowsColumnTypeScanType
}

type nullSafeRows struct {
	sqlRows
	reader *trackedReader
}

func (r *nullSafeRows) Next(dest []driver.Value) error {
	if err := r.sqlRows.Next(dest); err != nil {
		return err
	}
	row := r.reader.row
	r.reader.row++
	for _, i := range r.reader.lossy {
		if dest[i] == nil {
			continue
		}
		value, err := restoreNulls(reflect.ValueOf(dest[i]), r.reader.RecordBatch().Column(i), row)
		if err != nil {
			return err
		}
		dest[i] = value
	}
	return nil
}

// trackedReaderKey is the context key of the **trackedReader that a query sets
// when its result has nested columns.
type trackedReaderKey struct{}

// trackedReader exposes the batch and row that sqldriver is reading.
type trackedReader struct {
	array.RecordReader
	row   int
	lossy []int
}

func (r *trackedReader) Next() bool {
	r.row, r.lossy = 0, r.lossy[:0]
	if !r.RecordReader.Next() {
		return false
	}
	for i, column := range r.RecordBatch().Columns() {
		if _, nested := column.DataType().(arrow.NestedType); nested && isLossy(column) {
			r.lossy = append(r.lossy, i)
		}
	}
	return true
}

type trackedDriver struct{ adbc.Driver }

func (d trackedDriver) NewDatabase(opts map[string]string) (adbc.Database, error) {
	db, err := d.Driver.NewDatabase(opts)
	if err != nil {
		return nil, err
	}
	return trackedDatabase{db}, nil
}

type trackedDatabase struct{ adbc.Database }

func (d trackedDatabase) Open(ctx context.Context) (adbc.Connection, error) {
	conn, err := d.Database.Open(ctx)
	if err != nil {
		return nil, err
	}
	return trackedConnection{conn}, nil
}

type trackedConnection struct{ adbc.Connection }

// SetOption forwards adbc.PostInitOptions, which sqldriver needs for transactions.
func (c trackedConnection) SetOption(key, value string) error {
	if o, ok := c.Connection.(adbc.PostInitOptions); ok {
		return o.SetOption(key, value)
	}
	return adbc.Error{Code: adbc.StatusNotImplemented, Msg: "connection options are not supported"}
}

func (c trackedConnection) NewStatement() (adbc.Statement, error) {
	stmt, err := c.Connection.NewStatement()
	if err != nil {
		return nil, err
	}
	return trackedStatement{stmt}, nil
}

type trackedStatement struct{ adbc.Statement }

func (s trackedStatement) ExecuteQuery(ctx context.Context) (array.RecordReader, int64, error) {
	reader, affected, err := s.Statement.ExecuteQuery(ctx)
	target, ok := ctx.Value(trackedReaderKey{}).(**trackedReader)
	if err != nil || !ok {
		return reader, affected, err
	}
	for _, field := range reader.Schema().Fields() {
		if _, nested := field.Type.(arrow.NestedType); nested {
			*target = &trackedReader{RecordReader: reader}
			return *target, affected, nil
		}
	}
	return reader, affected, nil
}

// isLossy reports whether sqldriver loses information in the nested values of
// arr: a NULL element, the scale of a decimal, or UINT8 elements, whose Go slice
// looks like a blob.
func isLossy(arr arrow.Array) bool {
	switch a := arr.(type) {
	case *array.Map:
		return hasNulls(a.Items()) || isLossy(a.Keys()) || isLossy(a.Items())
	case array.ListLike:
		elements := a.ListValues()
		return hasNulls(elements) || elements.DataType().ID() == arrow.UINT8 || isLossy(elements)
	case *array.Struct:
		for i := range a.NumField() {
			if isLossy(a.Field(i)) {
				return true
			}
		}
	case *array.SparseUnion:
		for i := range a.NumFields() {
			if hasNulls(a.Field(i)) || isLossy(a.Field(i)) {
				return true
			}
		}
	case *array.Decimal128, *array.Decimal256:
		return true
	}
	return false
}

// hasNulls checks for a validity bitmap first, as NullN panics without one when
// the driver left the null count unknown.
func hasNulls(arr arrow.Array) bool {
	return len(arr.NullBitmapBytes()) > 0 && arr.NullN() > 0
}

// restoreNulls returns the normalized form of rv, the value sqldriver made of
// arr[i], with nil for every NULL in it and the scale of every decimal.
func restoreNulls(rv reflect.Value, arr arrow.Array, i int) (interface{}, error) {
	if arr.IsNull(i) {
		return nil, nil
	}
	rv = reflect.Indirect(rv)
	switch a := arr.(type) {
	case *array.Map:
		start, end := a.ValueOffsets(i)
		out := make(map[string]interface{}, end-start)
		for j := int(start); j < int(end); j++ {
			key, err := arreflect.AtAny(a.Keys(), j)
			if err != nil {
				return nil, fmt.Errorf("failed to read map key: %w", err)
			}
			name, err := restoreNulls(reflect.ValueOf(key), a.Keys(), j)
			if err != nil {
				return nil, err
			}
			// Go cannot look up a NaN key in rv, so read the value by position.
			item, err := arreflect.AtAny(a.Items(), j)
			if err != nil {
				return nil, fmt.Errorf("failed to read map value: %w", err)
			}
			value, err := restoreNulls(reflect.ValueOf(item), a.Items(), j)
			if err != nil {
				return nil, err
			}
			out[fmt.Sprint(name)] = value
		}
		return out, nil
	case array.ListLike:
		start, _ := a.ValueOffsets(i)
		elements := a.ListValues()
		if decimals, ok := elements.(*array.Decimal128); ok && !hasNulls(decimals) {
			// Not boxing the elements keeps arrays of decimals about as fast to read.
			out := make([]arrowconv.Decimal[decimal128.Num], rv.Len())
			for j := range out {
				out[j] = scaledDecimal(decimals, int(start)+j)
			}
			return out, nil
		}
		out := make([]interface{}, rv.Len())
		for j := range out {
			value, err := restoreNulls(rv.Index(j), elements, int(start)+j)
			if err != nil {
				return nil, err
			}
			out[j] = value
		}
		return out, nil
	case *array.Struct:
		fields := a.DataType().(*arrow.StructType)
		out := make(map[string]interface{}, a.NumField())
		for j := range a.NumField() {
			value, err := restoreNulls(rv.Field(j), a.Field(j), i)
			if err != nil {
				return nil, err
			}
			out[fields.Field(j).Name] = value
		}
		return out, nil
	case *array.SparseUnion:
		return restoreNulls(rv, a.Field(a.ChildID(i)), i)
	case *array.Decimal128:
		return scaledDecimal(a, i), nil
	case *array.Decimal256:
		return scaledDecimal(a, i), nil
	default:
		return NormalizeNestedValue(rv.Interface()), nil
	}
}

func scaledDecimal[N interface{ ToString(scale int32) string }](arr interface {
	arrow.Array
	Value(i int) N
}, i int,
) arrowconv.Decimal[N] {
	return arrowconv.Decimal[N]{Num: arr.Value(i), Scale: arr.DataType().(arrow.DecimalType).GetScale()}
}
