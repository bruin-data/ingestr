package oracle

import (
	"os"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOracleReadGCRestoresPreviousPercent(t *testing.T) {
	if _, configured := os.LookupEnv("GOGC"); configured {
		t.Skip("GOGC is set")
	}
	previous := debug.SetGCPercent(150)
	defer debug.SetGCPercent(previous)

	endFirst := beginOracleReadGC()
	endSecond := beginOracleReadGC()
	assert.Equal(t, oracleReadGCPercent, debug.SetGCPercent(oracleReadGCPercent))
	endFirst()
	endFirst()
	assert.Equal(t, oracleReadGCPercent, debug.SetGCPercent(oracleReadGCPercent))
	endSecond()
	assert.Equal(t, 150, debug.SetGCPercent(150))
}
