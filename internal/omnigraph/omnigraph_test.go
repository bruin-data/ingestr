package omnigraph

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

const testSchema = `
// comment
interface Stamped { updated_at: DateTime }
node Contact implements Stamped {
  contact_id: String @key
  email: String?
  tags: [String]?
  tier: enum(free, pro)
  @range(score, 0..10)
  score: F64?
}
node Doc {
  doc_id: String @key
  embedding: Vector(8)
  body: Blob?
}
node Note { body: String }
edge WorksAt: Contact -> Doc @card(0..) {
  role: String?
  @key(@src, @dst)
}
edge Mentions: Contact -> Doc { weight: I32? }
`

func TestParseSchema(t *testing.T) {
	s, err := ParseSchema(testSchema)
	require.NoError(t, err)
	require.Equal(t, []string{"Contact", "Doc", "Note", "WorksAt", "Mentions"}, s.Order)

	c := s.Types["Contact"]
	require.True(t, c.Keyed())
	require.Equal(t, []string{"contact_id"}, c.Key)
	p, ok := c.Prop("updated_at")
	require.True(t, ok, "interface property is inherited")
	require.Equal(t, KDateTime, p.Type.Kind)
	tags, _ := c.Prop("tags")
	require.Equal(t, KList, tags.Type.Kind)
	require.True(t, tags.Nullable)
	tier, _ := c.Prop("tier")
	require.Equal(t, []string{"free", "pro"}, tier.Type.Enums)

	d := s.Types["Doc"]
	emb, _ := d.Prop("embedding")
	require.Equal(t, 8, emb.Type.Dim)

	require.False(t, s.Types["Note"].Keyed())
	w := s.Types["WorksAt"]
	require.True(t, w.IsEdge)
	require.True(t, w.Keyed())
	require.Equal(t, []string{EdgeFrom, EdgeTo}, PrimaryKeys(w))
	require.False(t, s.Types["Mentions"].Keyed())

	_, err = s.Lookup("Nope")
	require.ErrorContains(t, err, "not declared")
	got, err := s.Lookup("contact")
	require.NoError(t, err)
	require.Equal(t, "Contact", got.Name)
}

func TestTableSchemaMapping(t *testing.T) {
	s, err := ParseSchema(testSchema)
	require.NoError(t, err)
	ts := TableSchema(s.Types["Doc"])
	names := ts.ColumnNames()
	require.Equal(t, []string{"doc_id", "embedding"}, names, "Blob is left out")
	require.Equal(t, []string{"doc_id"}, ts.PrimaryKeys)
	ts = TableSchema(s.Types["WorksAt"])
	require.Equal(t, []string{"_from", "_to", "role"}, ts.ColumnNames())
}

func TestParseURI(t *testing.T) {
	c, err := ParseURI("omnigraph://h:9/g?token=t&secure=false&branch=dev&batch_rows=100&atomic=true")
	require.NoError(t, err)
	require.Equal(t, "http://h:9", c.BaseURL)
	require.Equal(t, "g", c.Graph)
	require.Equal(t, "dev", c.Branch)
	require.Equal(t, 100, c.BatchRows)
	require.True(t, c.Atomic)

	c, err = ParseURI("omnigraph://h/g?token_endpoint=https://a/t&client_id=i&client_secret=s")
	require.NoError(t, err)
	require.NotNil(t, c.OAuth)
	require.Equal(t, "https://h", c.BaseURL)

	for uri, want := range map[string]string{
		"omnigraph://h/g":                         "needs token",
		"omnigraph://h/?token=t":                  "exactly one graph",
		"omnigraph://h/g?token=t&batch_rows=9000": "batch_rows",
		"omnigraph://h/g?client_id=x":             "OAuth client credentials need",
		"omnigraph://h/g?token=t&token_endpoint=e&client_id=i&client_secret=s": "both token and OAuth",
		"postgres://h/g": "must start with",
	} {
		_, err := ParseURI(uri)
		require.ErrorContains(t, err, want, uri)
	}
}

func buildBatch(t *testing.T, build func(b *array.RecordBuilder), fields ...arrow.Field) arrow.RecordBatch {
	t.Helper()
	rb := array.NewRecordBuilder(memory.NewGoAllocator(), arrow.NewSchema(fields, nil))
	defer rb.Release()
	build(rb)
	return rb.NewRecordBatch()
}

func TestEncode(t *testing.T) {
	ts := arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}
	rec := buildBatch(t, func(b *array.RecordBuilder) {
		b.Field(0).(*array.Int64Builder).AppendValues([]int64{9007199254740993, 5}, nil)
		b.Field(1).(*array.TimestampBuilder).AppendValues([]arrow.Timestamp{1767225600123456, 0}, nil)
		lb := b.Field(2).(*array.ListBuilder)
		lb.Append(true)
		lb.ValueBuilder().(*array.Float32Builder).AppendValues([]float32{0.1, 0.2}, nil)
		lb.AppendNull()
		b.Field(3).(*array.Float64Builder).AppendValues([]float64{1.5, 2}, []bool{true, false})
	},
		arrow.Field{Name: "n", Type: arrow.PrimitiveTypes.Int64},
		arrow.Field{Name: "t", Type: &ts},
		arrow.Field{Name: "v", Type: arrow.ListOf(arrow.PrimitiveTypes.Float32), Nullable: true},
		arrow.Field{Name: "f", Type: arrow.PrimitiveTypes.Float64, Nullable: true},
	)
	defer rec.Release()

	v, err := Encode(rec.Column(0), 0, PropType{Kind: KI64})
	require.NoError(t, err)
	require.Equal(t, "9007199254740993", string(v.(json.Number)), "int64 keeps all digits")
	_, err = Encode(rec.Column(0), 0, PropType{Kind: KI32})
	require.ErrorContains(t, err, "outside the range")
	_, err = Encode(rec.Column(0), 1, PropType{Kind: KU32})
	require.NoError(t, err)

	v, err = Encode(rec.Column(1), 0, PropType{Kind: KDateTime})
	require.NoError(t, err)
	require.Equal(t, "2026-01-01T00:00:00.123Z", v, "DateTime is cut to the millisecond Omnigraph accepts")
	v, err = Encode(rec.Column(1), 0, PropType{Kind: KDate})
	require.NoError(t, err)
	require.Equal(t, "2026-01-01", v)

	v, err = Encode(rec.Column(2), 0, PropType{Kind: KVector, Dim: 2})
	require.NoError(t, err)
	require.Len(t, v, 2)
	_, err = Encode(rec.Column(2), 0, PropType{Kind: KVector, Dim: 8})
	require.ErrorContains(t, err, "Vector(8)")
	v, err = Encode(rec.Column(2), 1, PropType{Kind: KVector, Dim: 2})
	require.NoError(t, err)
	require.Nil(t, v)

	v, err = Encode(rec.Column(3), 1, PropType{Kind: KF64})
	require.NoError(t, err)
	require.Nil(t, v)
	_, err = Encode(rec.Column(0), 0, PropType{Kind: KBlob})
	require.Error(t, err)
}

func TestDecode(t *testing.T) {
	v, err := Decode(json.RawMessage(`"2026-01-01T00:00:01.5"`), PropType{Kind: KDateTime})
	require.NoError(t, err)
	require.Equal(t, int64(1767225601), v.(interface{ Unix() int64 }).Unix())
	v, err = Decode(json.RawMessage(`18446744073709551615`), PropType{Kind: KU64})
	require.NoError(t, err)
	require.Equal(t, "18446744073709551615", v)
	v, err = Decode(json.RawMessage(`[1,2]`), PropType{Kind: KVector, Dim: 2})
	require.NoError(t, err)
	require.Equal(t, []any{1.0, 2.0}, v)
	v, err = Decode(json.RawMessage(`null`), PropType{Kind: KString})
	require.NoError(t, err)
	require.Nil(t, v)
}

func TestWriteClassifiesUncertainOutcome(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, APIContract, r.Header.Get("Omnigraph-Http-Api"))
		require.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"busy","code":"too_many_requests","disposition":{"effects":"none","action":"retry"}}`))
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"?","code":"outcome_unknown","disposition":{"effects":"unknown","action":"reconcile"}}`))
		}
	}))
	defer srv.Close()
	cfg, err := ParseURI("omnigraph://" + strings.TrimPrefix(srv.URL, "http://") + "/g?secure=false&token=tok")
	require.NoError(t, err)
	c := NewClient(cfg)
	_, err = c.Load(context.Background(), "main", "", "append", []byte("{}\n"))
	require.Equal(t, int32(2), calls.Load(), "429 is retried once, outcome_unknown is not")
	require.True(t, IsOutcomeUnknown(err))
}

func TestOAuthExchangeAndRefresh(t *testing.T) {
	var exchanges atomic.Int32
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		require.Equal(t, "client_credentials", r.Form.Get("grant_type"))
		require.Equal(t, "cid", r.Form.Get("client_id"))
		n := exchanges.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok" + string(rune('0'+n)), "expires_in": 3600})
	}))
	defer idp.Close()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		if len(seen) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"expired","code":"unauthorized","disposition":{"effects":"none","action":"refresh"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"schema_source":"node A { id2: String @key }"}`))
	}))
	defer srv.Close()
	cfg, err := ParseURI("omnigraph://" + strings.TrimPrefix(srv.URL, "http://") + "/g?secure=false&token_endpoint=" + idp.URL + "&client_id=cid&client_secret=sec")
	require.NoError(t, err)
	_, err = NewClient(cfg).Schema(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"Bearer tok1", "Bearer tok2"}, seen, "a 401 re-acquires the credential once")
	require.Equal(t, int32(2), exchanges.Load())
}

func TestEncodeJSONArrayFromSchemalessSource(t *testing.T) {
	b := array.NewStringBuilder(memory.NewGoAllocator())
	b.AppendValues([]string{`[1, 2.5]`, `["a"]`, `[1]`}, nil)
	arr := b.NewArray()
	defer arr.Release()
	ext := array.NewExtensionArrayWithStorage(schema.JSONArrowType, arr)
	defer ext.Release()

	v, err := Encode(ext, 0, PropType{Kind: KVector, Dim: 2})
	require.NoError(t, err)
	require.Len(t, v, 2)
	_, err = Encode(ext, 0, PropType{Kind: KVector, Dim: 3})
	require.ErrorContains(t, err, "Vector(3)")
	_, err = Encode(ext, 1, PropType{Kind: KVector, Dim: 1})
	require.ErrorContains(t, err, "is a string")
	_, err = Encode(ext, 2, PropType{Kind: KList, Elem: &PropType{Kind: KString}})
	require.ErrorContains(t, err, "is a number")
}
