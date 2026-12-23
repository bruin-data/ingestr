package adbc

import (
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRowsToArrowBatchScanReuse(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"name", "data"}).
		AddRow("first", []byte{1, 2}).
		AddRow(nil, []byte(nil)).
		AddRow("third", []byte{}).
		AddRow("last", []byte{3}))
	rows, err := db.QueryContext(t.Context(), "SELECT name, data FROM items")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "name", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "data", Type: arrow.BinaryTypes.Binary, Nullable: true},
	}, nil)

	first, count, err := RowsToArrowBatch(rows, sc, 0, 12)
	require.NoError(t, err)
	require.Equal(t, int64(3), count)
	defer first.Release()
	last, count, err := RowsToArrowBatch(rows, sc, 1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	defer last.Release()
	require.NoError(t, rows.Close())

	names := first.Column(0).(*array.String)
	data := first.Column(1).(*array.Binary)
	assert.Equal(t, "first", names.Value(0))
	assert.Equal(t, []byte{1, 2}, data.Value(0))
	assert.True(t, names.IsNull(1))
	assert.True(t, data.IsNull(1))
	assert.Equal(t, "third", names.Value(2))
	assert.True(t, data.IsValid(2))
	assert.Empty(t, data.Value(2))
	assert.Equal(t, "last", last.Column(0).(*array.String).Value(0))
	assert.Equal(t, []byte{3}, last.Column(1).(*array.Binary).Value(0))
}

func TestNormalizeNestedValue(t *testing.T) {
	t.Parallel()

	one, x, v := int32(1), "x", 1.5
	arr := []int32{1, 2}
	type inner struct {
		V *float64 `arrow:"v"`
	}
	type row struct {
		A      *int32    `arrow:"a"`
		BName  *string   `arrow:"b name"`
		Nested *inner    `arrow:"nested"`
		Arr    *[]int32  `arrow:"arr"`
		Null   *string   `arrow:"null"`
		TS     time.Time `arrow:"ts"`
	}
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	assert.Equal(t, map[string]interface{}{
		"a": int32(1), "b name": "x", "nested": map[string]interface{}{"v": 1.5},
		"arr": []interface{}{int32(1), int32(2)}, "null": nil, "ts": ts,
	}, NormalizeNestedValue(row{A: &one, BName: &x, Nested: &inner{V: &v}, Arr: &arr, TS: ts}))

	assert.Equal(t, map[string]interface{}{"7": "seven"}, NormalizeNestedValue(map[int32]string{7: "seven"}))
	assert.Equal(t,
		[]interface{}{map[string]interface{}{"v": 1.5}, map[string]interface{}{"v": nil}},
		NormalizeNestedValue([]inner{{V: &v}, {}}))

	for _, passthrough := range []interface{}{nil, "s", []byte("b"), []int32{1}, ts, int64(3)} {
		assert.Equal(t, passthrough, NormalizeNestedValue(passthrough))
	}
}

func TestColumnValueRepairsDuckDBJSON(t *testing.T) {
	t.Parallel()

	list := arrow.ListOf(arrow.BinaryTypes.String)
	for in, want := range map[string]string{
		`[{"a":NaN,"b":Infinity,"c":-Infinity},null]`: `[{"a":"NaN","b":"+Inf","c":"-Inf"},null]`,
		`[{"a":.50,"b":-.5,"c":[.1,1.5,-0.5]}]`:       `[{"a":0.50,"b":-0.5,"c":[0.1,1.5,-0.5]}]`,
		`[.5]`:                                        `[0.5]`,
		`[{"NaN":1,"b":"-Infinity .5","c":"\" NaN \\","d":NaN}]`: `[{"NaN":1,"b":"-Infinity .5","c":"\" NaN \\","d":"NaN"}]`,
		`[1,"x"]`: `[1,"x"]`,
		`["a\`:    `["a\`,
		``:        ``,
	} {
		assert.Equal(t, want, columnValue(in, list, false))
		assert.Equal(t, want, columnValue(in, arrow.BinaryTypes.String, true))
		assert.Equal(t, in, columnValue(in, arrow.BinaryTypes.String, false))
	}
}
