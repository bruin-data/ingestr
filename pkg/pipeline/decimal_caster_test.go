package pipeline

import (
	"bytes"
	"testing"

	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/numericguard"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/source/postgres"
	"github.com/bruin-data/ingestr/pkg/transformer"
	"github.com/stretchr/testify/require"
)

func TestDecimalCasterOnlyForSourcesThatReportRounding(t *testing.T) {
	columns := []schema.Column{
		{Name: "checked", DataType: schema.TypeDecimal, NumericCheck: schema.NumericChecked},
		{Name: "declared", DataType: schema.TypeDecimal},
	}

	other := &Pipeline{src: &noSnapshotBaselineSource{}, decimalLoss: numericguard.NewDestinationLoss(false)}
	require.Nil(t, other.decimalCaster(columns, true))

	p := &Pipeline{
		src:           postgres.NewPostgresSource(),
		decimalLoss:   numericguard.NewDestinationLoss(false),
		columnRenamer: transformer.NewColumnRenamer(map[string]string{"Amount": "amount_usd"}),
	}
	caster := p.decimalCaster(columns, true)
	require.True(t, caster.Checked("CHECKED"))
	require.False(t, caster.Checked("declared"))
	require.False(t, caster.Checked("amount_usd"))
}

func TestWarnNarrowDecimalColumns(t *testing.T) {
	decimal := func(scale int, check schema.NumericCheck) schema.Column {
		return schema.Column{Name: "v", DataType: schema.TypeDecimal, Precision: 38, Scale: scale, NumericCheck: check}
	}
	list := func(scale int, check schema.NumericCheck) schema.Column {
		return schema.Column{Name: "v", DataType: schema.TypeArray, ArrayType: schema.TypeDecimal, Precision: 38, Scale: scale, NumericCheck: check}
	}
	text := schema.Column{Name: "v", DataType: schema.TypeArray, ArrayType: schema.TypeString}
	for name, tt := range map[string]struct {
		source, existing schema.Column
		want             bool
	}{
		"decimal":           {decimal(18, schema.NumericChecked), decimal(9, 0), true},
		"array":             {list(18, schema.NumericChecked), list(9, 0), true},
		"array fits":        {list(18, schema.NumericChecked), list(18, 0), false},
		"array of text":     {list(18, schema.NumericChecked), text, false},
		"array from others": {list(18, schema.NumericUnchecked), list(9, 0), false},
	} {
		t.Run(name, func(t *testing.T) {
			prevOut, prevErr, prevMode := output.Current()
			t.Cleanup(func() { output.Init(prevOut, prevErr, prevMode) })
			var out bytes.Buffer
			output.Init(&out, &out, output.ModeText)

			p := &Pipeline{decimalLoss: numericguard.NewDestinationLoss(false)}
			table := source.SourceTableInfo{Name: "public.t", Schema: &schema.TableSchema{Columns: []schema.Column{tt.source}}}
			p.warnNarrowDecimalColumns(table, &schema.TableSchema{Columns: []schema.Column{tt.existing}})
			if !tt.want {
				require.Empty(t, out.String())
				return
			}
			require.Contains(t, out.String(), `table "public.t", column "v": the destination column is DECIMAL(38,9)`)
		})
	}
}

func TestKeepArrayDecimals(t *testing.T) {
	list := func(precision, scale int) schema.Column {
		return schema.Column{Name: "v", DataType: schema.TypeArray, ArrayType: schema.TypeDecimal, Precision: precision, Scale: scale}
	}
	run := func(existing schema.Column) schema.Column {
		final := &schema.TableSchema{Columns: []schema.Column{existing}}
		keepArrayDecimals(final, &schema.TableSchema{Columns: []schema.Column{list(38, 18)}})
		return final.Columns[0]
	}
	require.Equal(t, list(38, 18), run(list(0, 0)))
	require.Equal(t, list(38, 9), run(list(38, 9)))
}

func TestKeepUnboundedDecimals(t *testing.T) {
	decimal := func(precision, scale int) schema.Column {
		return schema.Column{Name: "v", DataType: schema.TypeDecimal, Precision: precision, Scale: scale}
	}
	for name, tt := range map[string]struct{ existing, source, want schema.Column }{
		"room above the declared precision": {decimal(0, 0), decimal(10, 2), decimal(40, 2)},
		"more than 38 integer digits":       {decimal(0, 0), decimal(60, 10), decimal(60, 10)},
		"highest scale":                     {decimal(0, 0), decimal(38, 38), decimal(76, 38)},
		"wide without decimals":             {decimal(0, 0), decimal(50, 0), decimal(50, 0)},
		"HUGEINT":                           {decimal(0, 0), decimal(38, 0), decimal(0, 0)},
		"integer":                           {decimal(0, 0), schema.Column{Name: "v", DataType: schema.TypeInt64}, decimal(0, 0)},
		"bounded":                           {decimal(38, 9), decimal(10, 2), decimal(38, 9)},
	} {
		t.Run(name, func(t *testing.T) {
			final := buildFinalSchema(
				&schema.TableSchema{Columns: []schema.Column{tt.existing}},
				&schema.TableSchema{Columns: []schema.Column{tt.source}}, nil)
			require.Equal(t, tt.want, final.Columns[0])
		})
	}
}

func TestFitWideDecimals(t *testing.T) {
	decimal := func(precision, scale int) schema.Column {
		return schema.Column{Name: "v", DataType: schema.TypeDecimal, Precision: precision, Scale: scale}
	}
	array := func(precision, scale int) schema.Column {
		return schema.Column{Name: "v", DataType: schema.TypeArray, ArrayType: schema.TypeDecimal, Precision: precision, Scale: scale}
	}
	key := func(col schema.Column) schema.Column {
		col.IsPrimaryKey = true
		return col
	}
	for name, tt := range map[string]struct {
		max          int
		column, want schema.Column
	}{
		"BIGNUMERIC":              {38, decimal(76, 38), decimal(38, 9)},
		"too many integer digits": {38, decimal(50, 10), decimal(38, 9)},
		"few decimals":            {38, decimal(40, 5), decimal(38, 5)},
		"no decimals":             {38, decimal(60, 0), decimal(38, 0)},
		"mostly decimals":         {38, decimal(39, 30), decimal(38, 29)},
		"wider limit":             {65, decimal(76, 38), decimal(65, 27)},
		"array":                   {38, array(76, 38), array(38, 9)},
		"fits":                    {38, decimal(38, 20), decimal(38, 20)},
		"bare":                    {38, decimal(0, 0), decimal(0, 0)},
		"scale above precision":   {38, decimal(40, 50), decimal(40, 50)},
		"key keeps its decimals":  {38, key(decimal(50, 10)), key(decimal(38, 10))},
		"key too wide to fit":     {38, key(decimal(76, 38)), key(decimal(76, 38))},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			prevOut, prevErr, prevMode := output.Current()
			t.Cleanup(func() { output.Init(prevOut, prevErr, prevMode) })
			output.Init(&out, &out, output.ModeText)
			s := &schema.TableSchema{Columns: []schema.Column{tt.column}}
			fitWideDecimals(s, tt.max, "duckdb")
			require.Equal(t, tt.want, s.Columns[0])
			shrunk := tt.want.Precision != tt.column.Precision || tt.want.Scale != tt.column.Scale
			require.Equal(t, shrunk, out.Len() > 0, "warns only when the type shrinks")
		})
	}
}
