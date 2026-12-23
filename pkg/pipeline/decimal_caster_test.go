package pipeline

import (
	"testing"

	"github.com/bruin-data/ingestr/pkg/numericguard"
	"github.com/bruin-data/ingestr/pkg/schema"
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
