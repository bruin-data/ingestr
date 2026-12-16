package oracleutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWithDefaultPrefetch(t *testing.T) {
	assert.Equal(t, "oracle://u:p@h:1521/svc?PREFETCH_ROWS=5000", WithDefaultPrefetch("oracle://u:p@h:1521/svc"))
	assert.Equal(t, "oracle://u:p@h:1521/?PREFETCH_ROWS=5000&SID=X", WithDefaultPrefetch("oracle://u:p@h:1521/?SID=X"))
	assert.Equal(t, "oracle://u:p@h:1521/svc?prefetch_rows=10", WithDefaultPrefetch("oracle://u:p@h:1521/svc?prefetch_rows=10"))
}

func TestWithOption(t *testing.T) {
	assert.Equal(t, "oracle://u:p@h:1521/svc?RAW_COLUMNS=TRUE", WithOption("oracle://u:p@h:1521/svc", "RAW_COLUMNS", "TRUE"))
	assert.Equal(t, "oracle://u:p@h:1521/svc?RAW_COLUMNS=TRUE", WithOption("oracle://u:p@h:1521/svc?raw_columns=false", "RAW_COLUMNS", "TRUE"))
}
