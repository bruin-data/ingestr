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

func TestKeepUnboundedDecimals(t *testing.T) {
	list := func(precision, scale int) schema.Column {
		return schema.Column{Name: "v", DataType: schema.TypeArray, ArrayType: schema.TypeDecimal, Precision: precision, Scale: scale}
	}
	decimal := func(precision, scale int) schema.Column {
		return schema.Column{Name: "v", DataType: schema.TypeDecimal, Precision: precision, Scale: scale}
	}
	run := func(p *Pipeline, existing, source schema.Column) schema.Column {
		final := &schema.TableSchema{Columns: []schema.Column{existing}}
		p.keepUnboundedDecimals(final, &schema.TableSchema{Columns: []schema.Column{source}})
		return final.Columns[0]
	}
	checked := &Pipeline{decimalLoss: numericguard.NewDestinationLoss(false)}
	require.Equal(t, list(38, 18), run(checked, list(0, 0), list(38, 18)))
	require.Equal(t, list(38, 9), run(checked, list(38, 9), list(38, 18)))
	require.Equal(t, list(0, 0), run(&Pipeline{}, list(0, 0), list(38, 18)), "arrays of other sources keep their behaviour")
	for _, p := range []*Pipeline{checked, {}} {
		require.Equal(t, decimal(40, 2), run(p, decimal(0, 0), decimal(10, 2)), "values may exceed the declared precision")
		require.Equal(t, decimal(76, 38), run(p, decimal(0, 0), decimal(76, 38)))
		require.Equal(t, decimal(50, 0), run(p, decimal(0, 0), decimal(50, 0)))
		require.Equal(t, decimal(0, 0), run(p, decimal(0, 0), decimal(38, 0)), "a HUGEINT can have 39 digits")
		require.Equal(t, decimal(38, 9), run(p, decimal(38, 9), decimal(10, 2)))
		require.Equal(t, decimal(0, 0), run(p, decimal(0, 0), schema.Column{Name: "v", DataType: schema.TypeInt64}))
	}
}
