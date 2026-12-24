package trino

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

const testLeaseTable = `"iceberg"."_bruin_staging"."lock"`

func acquireTestLease(ctx context.Context, d *TrinoDestination) (*trinoCDCRunLease, error) {
	lease, err := d.acquireTrinoTableLease(
		ctx, "iceberg", "lock", "CDC run lease", false, "another run holds it",
		trinoCDCLeaseTTL, trinoCDCLeaseHeartbeat, trinoCDCLeaseRetry, trinoCDCLeasePoll,
	)
	if err != nil {
		return nil, err
	}
	return lease.(*trinoCDCRunLease), nil
}

// crash ends the lease like a killed process: no more heartbeats and no release.
func (l *trinoCDCRunLease) crash() {
	l.releaseOnce.Do(func() {
		l.stopping.Store(true)
		close(l.stop)
		<-l.stopped
	})
}

func (l *trinoCDCRunLease) holds() bool {
	return !l.stopping.Load() && l.Err() == nil && !l.renewalOverdue()
}

func TestManagedCDCRunLeaseValidation(t *testing.T) {
	t.Parallel()
	_, err := NewTrinoDestination().AcquireManagedCDCRunLease(t.Context(), "conn-1")
	require.ErrorContains(t, err, "not connected")

	db, _, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = (&TrinoDestination{db: db, catalog: "iceberg"}).AcquireManagedCDCRunLease(t.Context(), "")
	require.ErrorContains(t, err, "empty")
	_, err = (&TrinoDestination{db: db}).AcquireManagedCDCRunLease(t.Context(), "conn-1")
	require.ErrorContains(t, err, "catalog")
}

func TestLeaseInstantUsesTheClockThatMovedFurther(t *testing.T) {
	t.Parallel()
	wall := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	start := leaseInstant{wall: wall, mono: time.Hour}
	require.Equal(t, 5*time.Minute, start.until(leaseInstant{wall: wall.Add(5 * time.Minute), mono: time.Hour}), "the machine slept")
	require.Equal(t, 5*time.Minute, start.until(leaseInstant{wall: wall.Add(-time.Hour), mono: time.Hour + 5*time.Minute}), "the clock was set back")
}

func TestLeaseSurvivesSlowTrino(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeLeaseTrino()
		lease, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		// One heartbeat in three takes longer than its timeout, and the others take 15 seconds.
		var n atomic.Int64
		f.setDelay(func(string) time.Duration {
			if n.Add(1)%3 == 0 {
				return 45 * time.Second
			}
			return 15 * time.Second
		})
		for range 3600 {
			time.Sleep(time.Second)
			require.True(t, lease.holds(), lease.Err())
		}
		f.setDelay(nil)
		time.Sleep(time.Minute)
		require.NoError(t, lease.Release())
	})
}

func TestLeaseIsLostAfterHalfItsTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeLeaseTrino()
		lease, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		f.setDelay(func(string) time.Duration { return 70 * time.Second })

		time.Sleep(59 * time.Second)
		require.True(t, lease.holds())
		time.Sleep(2 * time.Second)
		select {
		case <-lease.done:
		default:
			t.Fatal("the lease must be closed without anyone asking for it")
		}
		require.ErrorIs(t, lease.Err(), source.ErrConnectorLeaseLost)
		require.ErrorContains(t, lease.Err(), "Trino confirmed no heartbeat for 1m0s")
		require.ErrorContains(t, lease.Err(), "deadline exceeded")
		require.ErrorContains(t, lease.Err(), "Run the same command again")

		// The heartbeats sent before the loss still commit, but they do not bring the lease back.
		time.Sleep(5 * time.Minute)
		<-lease.Done()
		f.setDelay(nil)
		require.NoError(t, lease.Release())
	})
}

func TestLeaseTimeCountsFromSendingTheHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeLeaseTrino()
		f.setDelay(func(string) time.Duration { return 8 * time.Second })
		started := time.Now()
		lease, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		require.Equal(t, 28*time.Second, time.Since(started), "schema, takeover, create and owner check")
		require.Equal(t, 16*time.Second, lease.sinceRenewal())
		time.Sleep(12 * time.Second)
		require.Equal(t, 12*time.Second, lease.sinceRenewal(), "the first heartbeat was due at once and took 8 seconds")
		lease.crash()

		// Creating the lock took so long that its time is almost over, so it is renewed before it is used.
		f = newFakeLeaseTrino()
		f.setDelay(func(statement string) time.Duration {
			if strings.HasPrefix(statement, "CREATE TABLE") {
				return 100 * time.Second
			}
			return 0
		})
		lease, err = acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		require.Zero(t, lease.sinceRenewal())
		require.Equal(t, 1, f.count("UPDATE"))
		lease.crash()
	})
}

func TestLeaseIsLostWhenItsTableChanges(t *testing.T) {
	for name, test := range map[string]struct {
		rows []fakeLeaseRow
		want string
	}{
		"taken over": {[]fakeLeaseRow{{owner: "other"}}, "another run took it over"},
		"dropped":    {nil, "no longer exists"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeLeaseTrino()
				lease, err := acquireTestLease(t.Context(), f.connect(t, 0))
				require.NoError(t, err)
				f.put(testLeaseTable, test.rows...)
				time.Sleep(trinoCDCLeaseHeartbeat + time.Second)
				require.ErrorIs(t, lease.Err(), source.ErrConnectorLeaseLost)
				require.ErrorContains(t, lease.Err(), test.want)
				require.NoError(t, lease.Release(), "the loss is already reported")
				require.Equal(t, test.rows, f.rows(testLeaseTable), "a lock of another run must stay as it is")
			})
		})
	}
}

func TestLeaseTakeoverAfterKill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		output.Init(&out, io.Discard, output.ModeText)
		f := newFakeLeaseTrino()
		first, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		first.crash()

		killed := time.Now()
		second, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		require.InDelta(t, 120, time.Since(killed).Seconds(), 5)
		require.Contains(t, out.String(), "another run holds it. If that run is no longer active, its lock expires in 1m")
		require.Len(t, f.rows(testLeaseTable), 1)
		require.NoError(t, second.Release())

		started := time.Now()
		third, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		require.Zero(t, time.Since(started), "a released lock is free at once")

		_, err = acquireTestLease(t.Context(), f.connect(t, 0))
		require.ErrorContains(t, err, "another run holds it")
		require.InDelta(t, 150, time.Since(started).Seconds(), 5)
		require.True(t, third.holds())

		started = time.Now()
		go func() {
			time.Sleep(time.Minute)
			third.crash()
		}()
		fourth, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err, "the owner was killed while this run waited")
		require.InDelta(t, 180, time.Since(started).Seconds(), 12)
		require.NoError(t, fourth.Release())
	})
}

// Versions up to 1.1.104 insert a row for each heartbeat and take over 30 seconds after the newest one.
func TestLeaseWorksWithOlderVersions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeLeaseTrino()
		lease, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		for range 30 {
			time.Sleep(7 * time.Second)
			_, newest := newestLeaseRow(f.rows(testLeaseTable))
			olderVersionTakesOver := newest.Add(30 * time.Second)
			require.Greater(t, olderVersionTakesOver.Sub(time.Now().Add(-lease.sinceRenewal())), 119*time.Second)
		}
		lease.crash()

		var old []fakeLeaseRow
		for i := range 1000 {
			old = append(old, fakeLeaseRow{"old", time.Now().Add(-time.Duration(i) * 10 * time.Second)})
		}
		f.put(testLeaseTable, old...)
		started := time.Now()
		lease, err = acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		require.InDelta(t, 30, time.Since(started).Seconds(), 3)
		require.Len(t, f.rows(testLeaseTable), 1)
		require.NoError(t, lease.Release())
	})
}

// An unrelated run that finds an unfinished batch leaves it alone while its lock is held.
func TestLockWithoutWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newFakeLeaseTrino().connect(t, 0)
		acquire := func(poll time.Duration, tables ...string) (func() error, error) {
			release, _, err := d.acquireCDCTargetLockLeases(
				t.Context(), trinoCDCLeaseTTL, trinoCDCLeaseHeartbeat, trinoCDCLeaseRetry, poll, tables...,
			)
			return release, err
		}
		release, err := acquire(trinoCDCTargetLockPoll, "s.b")
		require.NoError(t, err)

		started := time.Now()
		_, err = acquire(trinoCDCLockNoWait, "s.a", "s.b", "s.c")
		require.ErrorContains(t, err, "another operation is mutating Trino target s.b")
		require.Zero(t, time.Since(started))

		require.NoError(t, release())
		release, err = acquire(trinoCDCLockNoWait, "s.a", "s.b", "s.c")
		require.NoError(t, err, "the failed attempt must not keep any lock")
		require.NoError(t, release())
	})
}

func TestLeaseIsFreedAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeLeaseTrino()
		d := f.connect(t, 0)

		// The run ends while a heartbeat hangs.
		lease, err := acquireTestLease(t.Context(), d)
		require.NoError(t, err)
		f.setDelay(func(statement string) time.Duration {
			if strings.HasPrefix(statement, "UPDATE") && !strings.Contains(statement, trinoCDCLeaseFreeOwner) {
				return 15 * time.Second
			}
			return 0
		})
		time.Sleep(trinoCDCLeaseHeartbeat + time.Second)
		started := time.Now()
		require.NoError(t, lease.Release())
		require.Zero(t, time.Since(started))
		requireFreeLease(t, f)
		time.Sleep(time.Minute)
		requireFreeLease(t, f)
		f.setDelay(nil)

		// The run is cancelled while it checks the lock it has just created.
		f.put(testLeaseTable)
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		defer cancel()
		f.setDelay(func(statement string) time.Duration {
			if strings.HasPrefix(statement, "SELECT MAX(") {
				return 10 * time.Second
			}
			return 0
		})
		_, err = acquireTestLease(ctx, d)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		requireFreeLease(t, f)
		f.setDelay(nil)

		// The takeover works, but its answer gets lost.
		f.setLose(func(statement string) bool { return strings.HasPrefix(statement, "MERGE") })
		started = time.Now()
		lease, err = acquireTestLease(t.Context(), d)
		require.NoError(t, err)
		require.Less(t, time.Since(started), 5*time.Second)
		f.setLose(nil)

		// Trino does not answer when the run ends.
		f.setDelay(func(string) time.Duration { return 10 * time.Minute })
		started = time.Now()
		require.ErrorContains(t, lease.Release(), "the next run can start once the lock expires, at most 2m0s from now")
		require.Equal(t, trinoCDCLeaseStatement, time.Since(started))
		time.Sleep(time.Hour)
	})
}

func requireFreeLease(t *testing.T, f *fakeLeaseTrino) {
	t.Helper()
	rows := f.rows(testLeaseTable)
	require.Len(t, rows, 1)
	require.Equal(t, trinoCDCLeaseFreeOwner, rows[0].owner)
	require.Greater(t, time.Since(rows[0].heartbeat), 23*time.Hour)
}

func TestLeaseTableIsTrimmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeLeaseTrino()
		lease, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		time.Sleep(3*24*time.Hour + 5*time.Second)
		require.True(t, lease.holds())
		heartbeats := f.count("UPDATE")
		require.InDelta(t, 3*24*360, heartbeats, 5)
		require.Len(t, f.rows(testLeaseTable), 1)
		require.Equal(t, 1, f.count("ALTER TABLE "+testLeaseTable+" SET PROPERTIES"))
		require.Equal(t, heartbeats/trinoCDCLeaseTrimEvery, f.count("ALTER TABLE "+testLeaseTable+" EXECUTE optimize"))
		require.Equal(t, heartbeats/trinoCDCLeaseTrimEvery, f.count("ALTER TABLE "+testLeaseTable+" EXECUTE expire_snapshots(retention_threshold => '300s')"))
		require.NoError(t, lease.Release())
	})
}

// Three runs compete for one lock while statements hang, get lost or commit after their client gave up,
// coordinators disagree about the time, and runs crash. At no time may two of them hold the lock.
func TestLeaseHasAtMostOneOwner(t *testing.T) {
	output.Init(io.Discard, io.Discard, output.ModeText)
	acquired, lost := 0, 0
	for seed := range int64(150) {
		synctest.Test(t, func(t *testing.T) {
			f := newFakeLeaseTrino()
			random := func(r *rand.Rand, limit time.Duration) time.Duration { return time.Duration(r.Int63n(int64(limit))) }
			faults := rand.New(rand.NewSource(seed))
			var outageEnds time.Time
			f.setDelay(func(string) time.Duration {
				f.mu.Lock()
				defer f.mu.Unlock()
				if time.Now().Before(outageEnds) {
					return time.Until(outageEnds) + random(faults, 10*time.Second)
				}
				if faults.Intn(40) == 0 {
					outageEnds = time.Now().Add(random(faults, 4*time.Minute))
				}
				return random(faults, 6*time.Second)
			})
			f.setLose(func(string) bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				return faults.Intn(25) == 0
			})

			owners := make([]*trinoCDCRunLease, 3)
			finished := make(chan struct{})
			for i := range owners {
				r := rand.New(rand.NewSource(seed*10 + int64(i)))
				d := f.connect(t, random(r, 50*time.Second)-25*time.Second)
				go func() {
					defer func() { finished <- struct{}{} }()
					for range 6 {
						time.Sleep(random(r, 30*time.Second))
						lease, err := acquireTestLease(t.Context(), d)
						if err != nil {
							continue
						}
						f.mu.Lock()
						owners[i] = lease
						acquired++
						f.mu.Unlock()
						for range r.Intn(200) {
							time.Sleep(time.Second)
							if !lease.holds() {
								f.mu.Lock()
								lost++
								f.mu.Unlock()
								break
							}
						}
						if r.Intn(2) == 0 {
							lease.crash()
						} else {
							_ = lease.Release()
						}
					}
				}()
			}
			for running := len(owners); running > 0; {
				select {
				case <-finished:
					running--
				case <-time.After(500 * time.Millisecond):
				}
				f.mu.Lock()
				held := 0
				for _, lease := range owners {
					if lease != nil && lease.holds() {
						held++
					}
				}
				f.mu.Unlock()
				require.LessOrEqual(t, held, 1, "seed %d: two runs hold the lock", seed)
			}
			time.Sleep(time.Hour)
		})
	}
	require.Greater(t, acquired, 300)
	require.Greater(t, lost, 20)
	t.Logf("%d locks acquired, %d lost", acquired, lost)
}
