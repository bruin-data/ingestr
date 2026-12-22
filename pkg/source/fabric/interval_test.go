package fabric

import (
	"testing"
	"time"

	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
)

func TestBuildSelectQueryFractionalIntervalEnd(t *testing.T) {
	columns := []schema.Column{
		{Name: "ts", DataType: schema.TypeTimestamp},
		{Name: "d", DataType: schema.TypeDate},
	}
	fraction := time.Date(2024, 1, 31, 23, 59, 59, 999999000, time.UTC)
	whole := time.Date(2024, 1, 31, 23, 59, 59, 0, time.UTC)

	tests := []struct {
		name string
		key  string
		end  time.Time
		want string
	}{
		{`fraction on timestamp`, `ts`, fraction, `<= CAST('2024-01-31 23:59:59.999999' AS datetime2(6))`},
		{`whole second`, `ts`, whole, `<= '2024-01-31 23:59:59'`},
		{`date column`, `d`, fraction, `<= '2024-01-31 23:59:59'`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query := buildSelectQuery("t", columns, source.ReadOptions{IncrementalKey: tt.key, IntervalEnd: &tt.end})
			assert.Contains(t, query, tt.want)
		})
	}
}
