package adbc

import (
	"context"

	"github.com/apache/arrow-adbc/go/adbc"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/bitutil"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// boxedField names the single field of the struct that boxElements wraps list
// elements and map values in.
const boxedField = "__ingestr_element"

// nullSafeDriver keeps NULLs inside lists and maps through sqldriver, which
// converts them to Go slices and maps of plain values and so turns each NULL
// into a zero value. Struct fields become pointers there, so elements that may
// be NULL are boxed in a one-field struct, which nestedValue unwraps.
type nullSafeDriver struct{ adbc.Driver }

func (d nullSafeDriver) NewDatabase(opts map[string]string) (adbc.Database, error) {
	db, err := d.Driver.NewDatabase(opts)
	if err != nil {
		return nil, err
	}
	return nullSafeDatabase{db}, nil
}

type nullSafeDatabase struct{ adbc.Database }

func (d nullSafeDatabase) Open(ctx context.Context) (adbc.Connection, error) {
	conn, err := d.Database.Open(ctx)
	if err != nil {
		return nil, err
	}
	return nullSafeConnection{conn}, nil
}

type nullSafeConnection struct{ adbc.Connection }

// SetOption forwards adbc.PostInitOptions, which sqldriver needs for transactions.
func (c nullSafeConnection) SetOption(key, value string) error {
	if o, ok := c.Connection.(adbc.PostInitOptions); ok {
		return o.SetOption(key, value)
	}
	return adbc.Error{Code: adbc.StatusNotImplemented, Msg: "connection options are not supported"}
}

func (c nullSafeConnection) NewStatement() (adbc.Statement, error) {
	stmt, err := c.Connection.NewStatement()
	if err != nil {
		return nil, err
	}
	return nullSafeStatement{stmt}, nil
}

type nullSafeStatement struct{ adbc.Statement }

func (s nullSafeStatement) ExecuteQuery(ctx context.Context) (array.RecordReader, int64, error) {
	reader, affected, err := s.Statement.ExecuteQuery(ctx)
	if err != nil {
		return nil, affected, err
	}
	for _, field := range reader.Schema().Fields() {
		if _, nested := field.Type.(arrow.NestedType); nested {
			return &nullSafeReader{RecordReader: reader}, affected, nil
		}
	}
	return reader, affected, nil
}

// nullSafeReader boxes the columns of each batch but keeps reporting the
// original schema, so column type names are unaffected.
type nullSafeReader struct {
	array.RecordReader
	batch arrow.RecordBatch
}

func (r *nullSafeReader) Next() bool {
	r.releaseBatch()
	if !r.RecordReader.Next() {
		return false
	}
	r.batch = boxBatch(r.RecordReader.RecordBatch())
	return true
}

func (r *nullSafeReader) RecordBatch() arrow.RecordBatch { return r.batch }

func (r *nullSafeReader) Record() arrow.RecordBatch { return r.batch }

func (r *nullSafeReader) Release() {
	r.releaseBatch()
	r.RecordReader.Release()
}

func (r *nullSafeReader) releaseBatch() {
	if r.batch != nil {
		r.batch.Release()
		r.batch = nil
	}
}

func boxBatch(batch arrow.RecordBatch) arrow.RecordBatch {
	fields := batch.Schema().Fields()
	columns := make([]arrow.Array, batch.NumCols())
	for i, column := range batch.Columns() {
		data := boxElements(column.Data())
		columns[i] = array.MakeFromData(data)
		data.Release()
		fields[i].Type = columns[i].DataType()
	}
	boxed := array.NewRecordBatch(arrow.NewSchema(fields, nil), columns, batch.NumRows())
	for _, column := range columns {
		column.Release()
	}
	return boxed
}

// boxElements returns data with the elements of every list and the values of
// every map in it boxed where needed, sharing all buffers. The caller releases
// the result.
func boxElements(data arrow.ArrayData) arrow.ArrayData {
	switch t := data.DataType().(type) {
	case *arrow.ListType:
		return boxList(data, func(e arrow.DataType) arrow.DataType { return arrow.ListOf(e) })
	case *arrow.LargeListType:
		return boxList(data, func(e arrow.DataType) arrow.DataType { return arrow.LargeListOf(e) })
	case *arrow.FixedSizeListType:
		return boxList(data, func(e arrow.DataType) arrow.DataType { return arrow.FixedSizeListOf(t.Len(), e) })
	case *arrow.MapType:
		entries := data.Children()[0]
		values := box(entries.Children()[1])
		defer values.Release()
		mapType := arrow.MapOf(t.KeyType(), values.DataType())
		boxed := withChildren(entries, mapType.Elem(), entries.Children()[0], values)
		defer boxed.Release()
		return withChildren(data, mapType, boxed)
	case *arrow.StructType:
		fields := t.Fields()
		children := make([]arrow.ArrayData, len(fields))
		for i, child := range data.Children() {
			children[i] = boxElements(child)
			defer children[i].Release()
			fields[i].Type = children[i].DataType()
		}
		return withChildren(data, arrow.StructOf(fields...), children...)
	default:
		data.Retain()
		return data
	}
}

func boxList(data arrow.ArrayData, listOf func(arrow.DataType) arrow.DataType) arrow.ArrayData {
	elements := box(data.Children()[0])
	defer elements.Release()
	return withChildren(data, listOf(elements.DataType()), elements)
}

// box wraps the elements in a one-field struct if any is NULL. UINT8 elements
// are always wrapped, as their Go slice is otherwise mistaken for a blob.
func box(elements arrow.ArrayData) arrow.ArrayData {
	inner := boxElements(elements)
	if !hasNulls(inner) && inner.DataType().ID() != arrow.UINT8 {
		return inner
	}
	defer inner.Release()
	boxedType := arrow.StructOf(arrow.Field{Name: boxedField, Type: inner.DataType(), Nullable: true})
	return array.NewData(boxedType, inner.Len(), []*memory.Buffer{nil}, []arrow.ArrayData{inner}, 0, 0)
}

func withChildren(data arrow.ArrayData, t arrow.DataType, children ...arrow.ArrayData) arrow.ArrayData {
	return array.NewData(t, data.Len(), data.Buffers(), children, data.NullN(), data.Offset())
}

func hasNulls(data arrow.ArrayData) bool {
	if data.NullN() != array.UnknownNullCount {
		return data.NullN() > 0
	}
	validity := data.Buffers()[0]
	return validity != nil && bitutil.CountSetBits(validity.Bytes(), data.Offset(), data.Len()) < data.Len()
}
