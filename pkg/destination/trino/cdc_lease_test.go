package trino

import (
	"bytes"
	"context"
	"fmt"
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
		lease, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		require.NoError(t, lease.Release())
		f.setDelay(func(string) time.Duration { return 8 * time.Second })
		started := time.Now()
		lease, err = acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		require.Equal(t, 16*time.Second, time.Since(started), "schema and takeover")
		require.Equal(t, 8*time.Second, lease.sinceRenewal())
		time.Sleep(11 * time.Second)
		require.Equal(t, 9*time.Second, lease.sinceRenewal(), "the first heartbeat was due after 2 seconds and took 8")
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
		time.Sleep(10 * time.Minute)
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

func TestWaitForActiveOlderVersionEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeLeaseTrino()
		d := f.connect(t, 0)
		old := olderVersion{f, "old"}
		require.True(t, old.tryAcquire())
		go old.hold(400 * time.Second)

		started := time.Now()
		_, err := acquireTestLease(t.Context(), d)
		require.ErrorContains(t, err, "another run holds it")
		require.InDelta(t, 150, time.Since(started).Seconds(), 5)

		// It ends while the next run waits.
		time.Sleep(150 * time.Second)
		started = time.Now()
		lease, err := acquireTestLease(t.Context(), d)
		require.NoError(t, err)
		require.InDelta(t, 130, time.Since(started).Seconds(), 10)
		require.NoError(t, lease.Release())
	})
}

func TestLeaseAcquisitionWhenTrinoStalls(t *testing.T) {
	output.Init(io.Discard, io.Discard, output.ModeText)
	slow := func(prefix string, d time.Duration) func(string) time.Duration {
		return func(statement string) time.Duration {
			if strings.HasPrefix(statement, prefix) {
				return d
			}
			return 0
		}
	}
	setup := func(t *testing.T) (*fakeLeaseTrino, *TrinoDestination) {
		f := newFakeLeaseTrino()
		d := f.connect(t, 0)
		lease, err := acquireTestLease(t.Context(), d)
		require.NoError(t, err)
		require.NoError(t, lease.Release())
		return f, d
	}

	t.Run("nothing answers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f, d := setup(t)
			f.setDelay(func(string) time.Duration { return 10 * time.Minute })
			started := time.Now()
			_, err := acquireTestLease(t.Context(), d)
			require.ErrorContains(t, err, "Trino has not confirmed it yet")
			require.ErrorContains(t, err, "deadline exceeded")
			require.InDelta(t, 150, time.Since(started).Seconds(), 45)

			f.setDelay(slow("MERGE", 10*time.Minute))
			started = time.Now()
			_, _, err = d.acquireCDCTargetLockLeases(t.Context(), trinoCDCLeaseTTL, trinoCDCLeaseHeartbeat, trinoCDCLeaseRetry, trinoCDCLockNoWait, "s.a")
			require.Error(t, err)
			require.Equal(t, trinoCDCLeaseStatement, time.Since(started))
			time.Sleep(time.Hour)
		})
	})
	t.Run("the takeover commits after its timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f, d := setup(t)
			f.setDelay(slow("MERGE", 50*time.Second))
			started := time.Now()
			lease, err := acquireTestLease(t.Context(), d)
			require.NoError(t, err)
			require.InDelta(t, 60, time.Since(started).Seconds(), 10)
			require.Zero(t, lease.sinceRenewal(), "it was renewed, because its takeover was sent long ago")
			time.Sleep(time.Minute)
			require.True(t, lease.holds())
			require.NoError(t, lease.Release())
		})
	})
	t.Run("the takeover commits after the run gave up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f, d := setup(t)
			f.setDelay(slow("MERGE", 50*time.Second))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := acquireTestLease(ctx, d)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			f.setDelay(nil)
			time.Sleep(time.Minute)

			started := time.Now()
			lease, err := acquireTestLease(t.Context(), d)
			require.NoError(t, err)
			require.Less(t, time.Since(started), trinoCDCLeaseTTL)
			require.NoError(t, lease.Release())
		})
	})
}

// An older version found the lock expired, but renames it only after another run became its owner. Until it has
// renamed it back, the lock table is missing.
func TestLeaseMovedAwayByOlderVersion(t *testing.T) {
	for _, suffix := range []string{"_expired_old", "_released_old"} {
		t.Run(suffix, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				output.Init(io.Discard, io.Discard, output.ModeText)
				f := newFakeLeaseTrino()
				moved := strings.TrimSuffix(testLeaseTable, `"`) + suffix + `"`
				first, err := acquireTestLease(t.Context(), f.connect(t, 0))
				require.NoError(t, err)
				// The owner's heartbeats hang, so it does not notice that its lock is gone.
				f.setDelay(func(statement string) time.Duration {
					if strings.HasPrefix(statement, "UPDATE") && strings.Contains(statement, first.token) {
						return time.Hour
					}
					return 0
				})
				older := olderVersion{f, "old"}
				require.True(t, older.rename(testLeaseTable, moved))
				started := time.Now()

				// A run that is stopped must not leave a lock that others could take at once.
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				_, err = acquireTestLease(ctx, f.connect(t, 0))
				require.ErrorIs(t, err, context.DeadlineExceeded)

				second, err := acquireTestLease(t.Context(), f.connect(t, 0))
				require.NoError(t, err)
				require.False(t, first.holds())
				require.Greater(t, time.Since(started), 119*time.Second)
				require.False(t, older.rename(moved, testLeaseTable))
				require.True(t, second.holds())
				require.NoError(t, second.Release())

				third, err := acquireTestLease(t.Context(), f.connect(t, 0))
				require.NoError(t, err)
				require.NoError(t, third.Release())
				time.Sleep(2 * time.Hour)
			})
		})
	}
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

func TestManagedRunLeaseContention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeLeaseTrino()
		owner, contender := f.connect(t, 0), f.connect(t, 0)
		lease, err := owner.AcquireManagedCDCRunLease(t.Context(), "orders")
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, err = contender.AcquireManagedCDCRunLease(ctx, "orders")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, lease.Err())
		require.NoError(t, lease.Release())

		started := time.Now()
		next, err := contender.AcquireManagedCDCRunLease(t.Context(), "orders")
		require.NoError(t, err)
		require.Zero(t, time.Since(started))
		require.NoError(t, next.Release())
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
		var checks atomic.Int64
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		defer cancel()
		f.setDelay(func(statement string) time.Duration {
			if strings.HasPrefix(statement, "SELECT table_name") && checks.Add(1) == 1 {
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
		time.Sleep(3*trinoCDCLeaseTrimEvery*trinoCDCLeaseHeartbeat + 5*time.Second)
		require.True(t, lease.holds())
		heartbeats := f.count("UPDATE")
		require.InDelta(t, 3*trinoCDCLeaseTrimEvery, heartbeats, 5)
		require.Len(t, f.rows(testLeaseTable), 1)
		require.Equal(t, 1, f.count("ALTER TABLE "+testLeaseTable+" SET PROPERTIES"))
		require.Equal(t, heartbeats/trinoCDCLeaseTrimEvery, f.count("ALTER TABLE "+testLeaseTable+" EXECUTE optimize"))
		require.Equal(t, heartbeats/trinoCDCLeaseTrimEvery, f.count("ALTER TABLE "+testLeaseTable+" EXECUTE expire_snapshots(retention_threshold => '300s')"))
		require.NoError(t, lease.Release())
	})
}

// The lock is back under its name when the next run looks for moved ones, and that run's own lock was moved away.
func TestLeaseMovedBackByOlderVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output.Init(io.Discard, io.Discard, output.ModeText)
		f := newFakeLeaseTrino()
		first, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		older, another := olderVersion{f, "old"}, olderVersion{f, "old2"}
		require.True(t, older.rename(testLeaseTable, older.moved("_expired_")))
		var checks atomic.Int64
		f.setDelay(func(statement string) time.Duration {
			if strings.HasPrefix(statement, "SELECT table_name") && checks.Add(1) == 1 {
				another.rename(testLeaseTable, another.moved("_expired_"))
				older.rename(older.moved("_expired_"), testLeaseTable)
			}
			return 0
		})
		_, err = acquireTestLease(t.Context(), f.connect(t, 0))
		require.ErrorContains(t, err, "another run holds it")
		require.NotZero(t, checks.Load())
		require.True(t, first.holds())
		require.NoError(t, first.Release())
	})
}

// Another older version created the lock table while the lock was moved away, and was then killed.
func TestTakeoverChecksForMovedLeases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output.Init(io.Discard, io.Discard, output.ModeText)
		f := newFakeLeaseTrino()
		first, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		f.setDelay(func(statement string) time.Duration {
			if strings.HasPrefix(statement, "UPDATE") && strings.Contains(statement, first.token) {
				return time.Hour
			}
			return 0
		})
		older := olderVersion{f, "old"}
		require.True(t, older.rename(testLeaseTable, older.moved("_expired_")))
		f.put(testLeaseTable, fakeLeaseRow{"killed", time.Now().Add(-29 * time.Second)})

		second, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)
		require.False(t, first.holds())
		require.NoError(t, second.Release())
		time.Sleep(2 * time.Hour)
	})
}

func TestTrimmingLeavesTimeForHeartbeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeLeaseTrino()
		lease, err := acquireTestLease(t.Context(), f.connect(t, 0))
		require.NoError(t, err)

		// Heartbeats are slow, so there is no time for it.
		f.setDelay(func(string) time.Duration { return 19 * time.Second })
		time.Sleep(time.Hour)
		require.True(t, lease.holds(), lease.Err())
		require.Zero(t, f.count("ALTER"))

		// It hangs, and then a heartbeat runs out of time and the next one is slow.
		var slow atomic.Int64
		f.setDelay(func(statement string) time.Duration {
			if strings.HasPrefix(statement, "ALTER") {
				slow.Store(2)
				return time.Hour
			}
			switch slow.Add(-1) {
			case 1:
				return time.Hour
			case 0:
				return 19 * time.Second
			}
			return 0
		})
		time.Sleep(3 * time.Hour)
		require.True(t, lease.holds(), lease.Err())
		require.Greater(t, f.count("ALTER"), 20)
		require.NoError(t, lease.Release())
		time.Sleep(time.Hour)
	})
}

// Three runs compete for one lock while statements hang, get lost or commit after their client gave up,
// coordinators disagree about the time, and runs crash. In every other round, two runs of an older version compete
// with them. At no time may two of the three hold the lock.
func TestLeaseHasAtMostOneOwner(t *testing.T) {
	output.Init(io.Discard, io.Discard, output.ModeText)
	t.Parallel()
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
			for i := range 2 * (seed % 2) {
				r := rand.New(rand.NewSource(-seed*10 - i - 1))
				go func() {
					for n := range 12 {
						time.Sleep(random(r, 30*time.Second))
						old := olderVersion{f, fmt.Sprintf("old%d_%d", i, n)}
						for range 40 {
							if old.tryAcquire() {
								old.hold(random(r, time.Minute))
								if r.Intn(2) == 0 {
									old.release()
								}
								break
							}
							time.Sleep(time.Second)
						}
					}
				}()
			}
			for i := range owners {
				r := rand.New(rand.NewSource(seed*10 + int64(i)))
				d := f.connect(t, random(r, 50*time.Second)-25*time.Second)
				d.newLeaseToken = nil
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
			time.Sleep(24 * time.Hour)
		})
	}
	require.Greater(t, acquired, 300)
	require.Greater(t, lost, 20)
	t.Logf("%d locks acquired, %d lost", acquired, lost)
}
