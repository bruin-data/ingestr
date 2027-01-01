package destination

import (
	"testing"

	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

func TestDeletePredicate(t *testing.T) {
	quote := func(s string) string { return `"` + s + `"` }
	token := &source.DeleteScope{Columns: []string{"app_token"}}
	withNames := &source.DeleteScope{Columns: []string{"app_token"}, FallbackColumns: []string{"app", "store_type"}}
	const inToken = `t."app_token" IN (SELECT ingestr_staged."app_token" FROM stg ingestr_staged)`

	for _, tt := range []struct {
		name      string
		scope     *source.DeleteScope
		user      string
		alias     string
		rowValues bool
		castLOB   string
		want      string
	}{
		{name: "nothing set", alias: "t"},
		{name: "user predicate only", alias: "t", user: "t.day > 1", want: "t.day > 1"},
		{name: "scope", scope: token, alias: "t", want: inToken},
		{name: "scope without alias", scope: token, want: `"app_token" IN (SELECT ingestr_staged."app_token" FROM stg ingestr_staged)`},
		{name: "or in user predicate stays inside the scope", scope: token, alias: "t", user: "a OR b", want: inToken + " AND (a OR b)"},
		{name: "fallback with row values", scope: withNames, alias: "t", rowValues: true, want: "(" + inToken + ` OR (t."app_token" IS NULL AND (t."app", t."store_type") IN (SELECT ingestr_staged."app", ingestr_staged."store_type" FROM stg ingestr_staged)))`},
		{name: "strings stored as LOBs", scope: token, alias: "t", castLOB: "TO_CHAR(%s)", want: `TO_CHAR(t."app_token") IN (SELECT TO_CHAR(ingestr_staged."app_token") FROM stg ingestr_staged)`},
		{name: "fallback without row values", scope: withNames, alias: "t", want: "(" + inToken + ` OR (t."app_token" IS NULL AND EXISTS (SELECT 1 FROM stg ingestr_staged WHERE ingestr_staged."app" = t."app" AND ingestr_staged."store_type" = t."store_type")))`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := DeleteInsertOptions{Scope: tt.scope, IncrementalPredicate: tt.user}
			require.Equal(t, tt.want, opts.DeletePredicate(tt.alias, "stg", quote, tt.rowValues, tt.castLOB))
		})
	}
}
