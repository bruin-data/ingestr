package oracleutil

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeConnector struct {
	delay time.Duration
	err   error
}

func (c fakeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	select {
	case <-time.After(c.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if c.err != nil {
		return nil, c.err
	}
	return fakeConn{}, nil
}
func (c fakeConnector) Driver() driver.Driver { return nil }

type fakeConn struct{}

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func TestOpenFirstPrefersEarlierCandidates(t *testing.T) {
	connectors := map[string]fakeConnector{
		"sid":     {delay: 30 * time.Millisecond},
		"service": {delay: time.Millisecond},
		"bad":     {delay: time.Millisecond, err: errors.New("ORA-12505")},
	}
	open := func(s string) (*sql.DB, error) { return sql.OpenDB(connectors[s]), nil }

	_, got, err := OpenFirst(context.Background(), []string{"sid", "service"}, open, nil)
	require.NoError(t, err)
	assert.Equal(t, "sid", got, "a slower earlier candidate still wins")

	var mu sync.Mutex
	var failed []string
	start := time.Now()
	_, got, err = OpenFirst(context.Background(), []string{"bad", "service"}, open, func(s string, _ error) {
		mu.Lock()
		failed = append(failed, s)
		mu.Unlock()
	})
	require.NoError(t, err)
	assert.Equal(t, "service", got)
	assert.Equal(t, []string{"bad"}, failed)
	assert.Less(t, time.Since(start), 25*time.Millisecond)

	_, _, err = OpenFirst(context.Background(), []string{"bad"}, open, nil)
	assert.ErrorContains(t, err, "ORA-12505")
}
