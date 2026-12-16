package oracleutil

import (
	"context"
	"database/sql"
	"errors"
)

// OpenFirst opens and pings every candidate connection string at once and
// returns the first one in list order that works, so a URI that has to fall
// back (for example from SID to service name) costs one round trip instead of
// two. Later candidates are only used after every earlier one has failed;
// the pools that are not returned are closed.
func OpenFirst(ctx context.Context, connStrs []string, open func(string) (*sql.DB, error), onFail func(string, error)) (*sql.DB, string, error) {
	if len(connStrs) == 0 {
		return nil, "", errors.New("no connection strings to try")
	}
	type result struct {
		db  *sql.DB
		err error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make([]chan result, len(connStrs))
	for i, connStr := range connStrs {
		results[i] = make(chan result, 1)
		go func() {
			db, err := open(connStr)
			if err == nil {
				if err = db.PingContext(ctx); err != nil {
					_ = db.Close()
					db = nil
				}
			}
			results[i] <- result{db: db, err: err}
		}()
	}

	var chosen *sql.DB
	var chosenStr string
	var lastErr error
	for i, ch := range results {
		r := <-ch
		switch {
		case r.err != nil:
			if chosen == nil {
				lastErr = r.err
				if onFail != nil {
					onFail(connStrs[i], r.err)
				}
			}
		case chosen == nil:
			chosen, chosenStr = r.db, connStrs[i]
			cancel()
		default:
			_ = r.db.Close()
		}
	}
	if chosen == nil {
		return nil, "", lastErr
	}
	return chosen, chosenStr, nil
}
