package oracle

import (
	"os"
	"runtime/debug"
	"sync"
)

// go-ora allocates every fetched value separately, so a read spends a large
// share of its critical path in GC assists. Like the MySQL source, raise
// GOGC while Oracle reads run unless the user set it; the process's soft
// memory limit still bounds the heap.
const oracleReadGCPercent = 200

var oracleReadGC struct {
	sync.Mutex
	readers  int
	previous int
}

func beginOracleReadGC() func() {
	if _, configured := os.LookupEnv("GOGC"); configured {
		return func() {}
	}
	oracleReadGC.Lock()
	if oracleReadGC.readers == 0 {
		oracleReadGC.previous = debug.SetGCPercent(oracleReadGCPercent)
	}
	oracleReadGC.readers++
	oracleReadGC.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			oracleReadGC.Lock()
			oracleReadGC.readers--
			if oracleReadGC.readers == 0 {
				debug.SetGCPercent(oracleReadGC.previous)
			}
			oracleReadGC.Unlock()
		})
	}
}
