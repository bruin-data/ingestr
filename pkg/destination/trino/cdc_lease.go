package trino

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/source"
)

// The lock keeps two runs from writing to the same target at the same time. It is a table with one row, the
// owner and its last heartbeat, and it guarantees that two live runs never both hold it:
//
//   - The owner counts the lock as lost once ttl/2 has passed since it sent the last heartbeat that Trino
//     confirmed, whether or not it can still reach Trino. A heartbeat that is confirmed later does not bring
//     the lock back.
//   - Another run takes the lock over only when Trino's own clock says that the heartbeat is older than ttl.
//     No clock of a machine that runs ingestr is compared with another one. The other half of the ttl is the
//     margin for a coordinator whose clock differs, and for a write that was sent just before the limit.
//   - Heartbeat, takeover and release are single statements that change the same row, so Iceberg lets only one
//     of two concurrent ones commit. Heartbeat and release only change a row that still has this owner.
//   - The table is never renamed or dropped. Trino can't make that depend on the owner, so a statement that
//     runs long after its client gave up would remove the lock of the next run.
//
// Versions that insert a row for each heartbeat take over trinoCDCLeaseGrace after the newest one, whatever
// ttl the owner has. Heartbeats are therefore written ttl-trinoCDCLeaseGrace ahead of the current time, and
// every version applies the same rule to them. Those versions also rename a lock table to take it over, even if
// another run became its owner a moment earlier, and then rename it back. A run that creates a missing lock table,
// or takes over an expired one, therefore first waits until no lock that was moved away like this is still valid.
const (
	trinoCDCLeaseSchema     = "_bruin_staging"
	trinoCDCLeaseTTL        = 120 * time.Second
	trinoCDCLeaseGrace      = 30 * time.Second
	trinoCDCLeaseHeartbeat  = 10 * time.Second
	trinoCDCLeaseStatement  = 20 * time.Second
	trinoCDCLeaseRetry      = 2 * time.Second
	trinoCDCLeasePoll       = 2 * time.Second
	trinoCDCTargetLockPoll  = 200 * time.Millisecond
	trinoCDCLeaseAcquire    = 30 * time.Second  // on top of the ttl, for the takeover itself
	trinoCDCLockNoWait      = time.Duration(-1) // as the poll interval: give up if another run has the lock
	trinoCDCLeaseNotice     = 5 * time.Second
	trinoCDCLeaseTrimEvery  = 30
	trinoCDCLeaseTrimKeep   = 5 * time.Minute
	trinoCDCLeaseFreeOwner  = "released"
	trinoCDCTargetLockLabel = "target lock"
)

type trinoCDCRunLease struct {
	d          *TrinoDestination
	catalog    string
	schema     string
	name       string
	token      string
	label      string
	notRunLoss bool

	ttl         time.Duration
	heartbeatIv time.Duration
	retryIv     time.Duration
	pollIv      time.Duration
	trimEvery   int
	trimKeep    time.Duration

	renewed     atomic.Pointer[leaseInstant]
	stopping    atomic.Bool
	propertySet atomic.Bool
	lastErr     error

	// The state of the acquisition.
	schemaReady bool
	contended   bool
	maybeHeld   bool
	checkMoved  bool
	acquireErr  error
	expiresIn   time.Duration
	lastSeen    string // the owner's last heartbeat
	unchanged   time.Time

	done        chan struct{}
	stop        chan struct{}
	stopped     chan struct{}
	doneOnce    sync.Once
	releaseOnce sync.Once
	mu          sync.Mutex
	err         error
	releaseErr  error
}

// leaseInstant is a point in time on both clocks of this machine. The monotonic clock stands still while the
// machine sleeps, and the wall clock can be set back.
type leaseInstant struct {
	wall time.Time
	mono time.Duration
}

var leaseClockStart = time.Now()

func leaseNow() leaseInstant {
	now := time.Now()
	return leaseInstant{wall: now.Round(0), mono: now.Sub(leaseClockStart)}
}

func (i leaseInstant) until(now leaseInstant) time.Duration {
	return max(now.wall.Sub(i.wall), now.mono-i.mono)
}

func (d *TrinoDestination) AcquireManagedCDCRunLease(ctx context.Context, connectorID string) (source.ConnectorLease, error) {
	return d.acquireManagedCDCRunLeaseWithTimings(
		ctx,
		connectorID,
		trinoCDCLeaseTTL,
		trinoCDCLeaseHeartbeat,
		trinoCDCLeaseRetry,
		trinoCDCLeasePoll,
	)
}

func (d *TrinoDestination) acquireManagedCDCRunLeaseWithTimings(
	ctx context.Context,
	connectorID string,
	ttl, heartbeatIv, retryIv, pollIv time.Duration,
) (source.ConnectorLease, error) {
	if d.db == nil {
		return nil, errors.New("trino destination is not connected")
	}
	if connectorID == "" {
		return nil, errors.New("managed CDC connector ID is empty")
	}
	if d.catalog == "" {
		return nil, errors.New("trino managed CDC run lease requires a catalog")
	}
	var err error
	if ctx, err = d.maybeRecoverInterruptedAtomicBatches(ctx); err != nil {
		return nil, err
	}

	sum := sha256.Sum256([]byte(connectorID))
	return d.acquireTrinoTableLease(
		ctx,
		d.catalog,
		"cdc_lease_"+hex.EncodeToString(sum[:10]),
		"CDC run lease",
		false,
		fmt.Sprintf("another CDC run already owns connector %s", connectorID),
		ttl,
		heartbeatIv,
		retryIv,
		pollIv,
	)
}

type trinoTargetLockSpec struct {
	canonicalKey string
	catalog      string
	table        string
}

func (d *TrinoDestination) acquireCDCTargetLocks(
	ctx context.Context,
	tables ...string,
) (func() error, func() error, error) {
	return d.acquireCDCTargetLocksWithTimings(
		ctx,
		trinoCDCLeaseTTL,
		trinoCDCLeaseHeartbeat,
		trinoCDCLeaseRetry,
		trinoCDCTargetLockPoll,
		tables...,
	)
}

// acquireCDCTargetLocksWithTimings acquires the target locks and then settles any interrupted atomic
// batch that still journals one of these targets, so no write lands on a target whose crashed batch
// would later be rolled back over it.
func (d *TrinoDestination) acquireCDCTargetLocksWithTimings(
	ctx context.Context,
	ttl, heartbeatIv, retryIv, pollIv time.Duration,
	tables ...string,
) (func() error, func() error, error) {
	releaseAll, verifyHeld, specs, err := d.acquireCDCTargetLockSpecs(ctx, ttl, heartbeatIv, retryIv, pollIv, tables...)
	if err != nil {
		return nil, nil, err
	}
	if err := d.settlePendingAtomicBatchesForTargets(ctx, specs, verifyHeld); err != nil {
		_ = releaseAll()
		return nil, nil, err
	}
	return releaseAll, verifyHeld, nil
}

func (d *TrinoDestination) acquireCDCTargetLockLeases(
	ctx context.Context,
	ttl, heartbeatIv, retryIv, pollIv time.Duration,
	tables ...string,
) (func() error, func() error, error) {
	releaseAll, verifyHeld, _, err := d.acquireCDCTargetLockSpecs(ctx, ttl, heartbeatIv, retryIv, pollIv, tables...)
	return releaseAll, verifyHeld, err
}

func (d *TrinoDestination) acquireCDCTargetLockSpecs(
	ctx context.Context,
	ttl, heartbeatIv, retryIv, pollIv time.Duration,
	tables ...string,
) (func() error, func() error, []trinoTargetLockSpec, error) {
	if d.db == nil {
		return nil, nil, nil, errors.New("trino destination is not connected")
	}
	seen := make(map[string]struct{}, len(tables))
	specs := make([]trinoTargetLockSpec, 0, len(tables))
	for _, table := range tables {
		catalog, schemaName, tableName, err := d.resolveTableName(table)
		if err != nil {
			return nil, nil, nil, err
		}
		key := destination.CDCTargetKey(strings.ToLower(catalog), strings.ToLower(schemaName), strings.ToLower(tableName))
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		specs = append(specs, trinoTargetLockSpec{
			canonicalKey: key,
			catalog:      catalog,
			table:        table,
		})
	}
	slices.SortFunc(specs, func(a, b trinoTargetLockSpec) int {
		return strings.Compare(a.canonicalKey, b.canonicalKey)
	})

	acquired := make([]*trinoCDCRunLease, 0, len(specs))
	releaseAll := func() error {
		errs := make([]error, len(acquired))
		var lost sync.WaitGroup
		for i, l := range slices.Backward(acquired) {
			if l.Err() == nil {
				errs[i] = l.Release()
				continue
			}
			// Trino may not be answering, so do not wait for each of them in turn.
			lost.Go(func() { errs[i] = l.Release() })
		}
		lost.Wait()
		return errors.Join(errs...)
	}
	for _, spec := range specs {
		leaseIface, err := d.acquireTrinoTableLease(
			ctx,
			spec.catalog,
			"cdc_tlock_"+destination.CDCTargetKeyDigest(spec.canonicalKey),
			trinoCDCTargetLockLabel,
			true,
			fmt.Sprintf("another operation is mutating Trino target %s", spec.table),
			ttl,
			heartbeatIv,
			retryIv,
			pollIv,
		)
		if err != nil {
			_ = releaseAll()
			return nil, nil, nil, err
		}
		acquired = append(acquired, leaseIface.(*trinoCDCRunLease))
	}

	verifyHeld := func() error {
		for _, l := range acquired {
			select {
			case <-l.Done():
				return l.Err()
			default:
			}
		}
		return nil
	}
	return releaseAll, verifyHeld, specs, nil
}

func (d *TrinoDestination) acquireTrinoTableLease(
	ctx context.Context,
	catalog, name, label string,
	notRunLoss bool,
	timeoutReason string,
	ttl, heartbeatIv, retryIv, pollIv time.Duration,
) (source.ConnectorLease, error) {
	var token string
	if d.newLeaseToken != nil {
		var err error
		token, err = d.newLeaseToken()
		if err != nil {
			return nil, fmt.Errorf("generate Trino %s token: %w", label, err)
		}
	} else {
		tokenBytes := make([]byte, 12)
		if _, err := rand.Read(tokenBytes); err != nil {
			return nil, fmt.Errorf("generate Trino %s token: %w", label, err)
		}
		token = hex.EncodeToString(tokenBytes)
	}
	lease := &trinoCDCRunLease{
		d:           d,
		catalog:     catalog,
		schema:      trinoCDCLeaseSchema,
		name:        name,
		token:       token,
		label:       label,
		notRunLoss:  notRunLoss,
		ttl:         ttl,
		heartbeatIv: heartbeatIv,
		retryIv:     retryIv,
		pollIv:      pollIv,
		trimEvery:   trinoCDCLeaseTrimEvery,
		trimKeep:    trinoCDCLeaseTrimKeep,
		done:        make(chan struct{}),
		stop:        make(chan struct{}),
		stopped:     make(chan struct{}),
	}

	start := time.Now()
	nextNotice := trinoCDCLeaseNotice
	for {
		acquired, err := lease.tryAcquire(ctx)
		if err != nil {
			lease.abandonAcquire()
			return nil, err
		}
		if acquired {
			go lease.monitor()
			return lease, nil
		}
		reason := timeoutReason
		if lease.lastSeen == "" && lease.acquireErr != nil {
			reason = "Trino has not confirmed it yet"
		}
		waited := time.Since(start)
		limit := lease.ttl + trinoCDCLeaseAcquire
		if lease.pollIv == trinoCDCLockNoWait || waited > 2*limit || waited > limit && !lease.expiresSoon() {
			lease.abandonAcquire()
			if lease.pollIv == trinoCDCLockNoWait {
				return nil, errors.New(reason)
			}
			err := fmt.Errorf("%s (Trino lease %s); gave up after waiting %s", reason, lease.fqn(), waited.Round(time.Second))
			if lease.acquireErr != nil {
				err = fmt.Errorf("%w; the last attempt to get it failed: %w", err, lease.acquireErr)
			}
			return nil, err
		}
		if waited >= nextNotice {
			nextNotice = waited + trinoCDCLeaseGrace
			if reason == timeoutReason {
				reason += fmt.Sprintf(". If that run is no longer active, its lock expires in %s and this run continues", max(lease.expiresIn, 0).Round(time.Second))
			}
			output.Warnf("Waiting for the Trino %s %s: %s\n", label, lease.fqn(), reason)
		}
		select {
		case <-ctx.Done():
			lease.abandonAcquire()
			return nil, ctx.Err()
		case <-time.After(lease.pollIv):
		}
	}
}

// expiresSoon reports that the owner stopped renewing the lock while this run waited, for example because it was
// killed.
func (l *trinoCDCRunLease) expiresSoon() bool {
	return l.lastSeen != "" && l.expiresIn > -trinoCDCLeaseAcquire && time.Since(l.unchanged) > 3*l.heartbeatIv
}

func (l *trinoCDCRunLease) fqn() string {
	return qualifyTrinoTable(l.catalog, l.schema, l.name)
}

// heartbeatSQL is the heartbeat of a lock that is valid for ttl from now on.
func (l *trinoCDCRunLease) heartbeatSQL() string {
	return fmt.Sprintf("CURRENT_TIMESTAMP + INTERVAL '%d' SECOND", int64((l.ttl-trinoCDCLeaseGrace)/time.Second))
}

func (l *trinoCDCRunLease) tryAcquire(ctx context.Context) (bool, error) {
	if !l.schemaReady {
		_, err := boundedCall(ctx, trinoCDCLeaseStatement, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, l.d.ensureSchemaExists(ctx, l.catalog, l.schema)
		})
		if err != nil {
			return false, l.attemptError(ctx, fmt.Errorf("ensure Trino %s schema: %w", l.label, err))
		}
		l.schemaReady = true
	}
	if !l.contended {
		// Nearly every lock is free, so try that before looking at it.
		if decided, acquired, err := l.takeOver(ctx, true); decided {
			return acquired, err
		}
	}

	owner, expiresIn, err := l.holderStatus(ctx)
	switch {
	case isTrinoMissingObject(err):
		return l.create(ctx)
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, l.attemptError(ctx, err)
	}
	l.expiresIn = expiresIn
	if owner == l.token {
		// An earlier attempt succeeded, but its answer was lost, or it has to wait for a lock that was moved away.
		return l.confirmAcquired(ctx, leaseInstant{})
	}
	if expiresIn >= 0 {
		return false, nil
	}
	_, acquired, err := l.takeOver(ctx, false)
	return acquired, err
}

// attemptError returns the error that ends the acquisition. A statement that only ran out of time does not.
func (l *trinoCDCRunLease) attemptError(ctx context.Context, err error) error {
	l.acquireErr = err
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		config.Debug("[TRINO] CDC lease %s: %v", l.fqn(), err)
		return nil
	}
	return err
}

// takeOver takes a lock that was released or, unless onlyFree is set, one that has expired. It reports whether that
// decided this attempt.
func (l *trinoCDCRunLease) takeOver(ctx context.Context, onlyFree bool) (decided, acquired bool, err error) {
	if !onlyFree {
		l.checkMoved = true
	}
	sent := leaseNow()
	changed, err := l.changedRows(ctx, l.takeoverSQL(onlyFree))
	if isTrinoMissingObject(err) {
		acquired, err = l.create(ctx)
		return true, acquired, err
	}
	l.contended = true
	if err != nil {
		// Another run was faster, the owner is back, or the answer was lost. The next attempt finds out.
		l.maybeHeld = true
		if !isTrinoCommitConflict(err) {
			l.acquireErr = err
		}
		config.Debug("[TRINO] Could not take over CDC lease %s: %v", l.fqn(), err)
		if isTrinoAccessDenied(err) || isTrinoUnsupportedStatement(err) {
			return true, false, fmt.Errorf("acquire Trino CDC lease %s: %w", l.fqn(), err)
		}
		return true, false, ctx.Err()
	}
	if changed == 0 {
		return false, false, nil
	}
	l.maybeHeld = true
	if strings.HasPrefix(l.token, "0") {
		// Locks are often held for less than a heartbeat, so one in 16 tidies up after the others.
		l.trim(ctx, trinoCDCLeaseStatement)
	}
	acquired, err = l.confirmAcquired(ctx, sent)
	return true, acquired, err
}

func (l *trinoCDCRunLease) create(ctx context.Context) (bool, error) {
	createSQL := fmt.Sprintf(
		`CREATE TABLE %s AS SELECT CAST(%s AS VARCHAR) AS %s, %s AS %s`,
		l.fqn(),
		escapeString(l.token),
		quoteIdentifier("owner"),
		l.heartbeatSQL(),
		quoteIdentifier("heartbeat"),
	)
	l.contended = true
	l.checkMoved = true
	sent := leaseNow()
	_, err := l.changedRows(ctx, createSQL)
	if isTrinoAlreadyExists(err) {
		return false, nil
	}
	l.maybeHeld = true
	if isTrinoCommitConflict(err) {
		return false, nil
	}
	if err != nil {
		config.LogFailedQuery(createSQL, err)
		return false, l.attemptError(ctx, fmt.Errorf("acquire Trino CDC run lease: %w", err))
	}
	return l.confirmAcquired(ctx, sent)
}

// confirmAcquired starts the lock at the time its statement was sent. If that statement was so slow that much
// of the lock's time is already gone, it needs a fresh heartbeat first.
func (l *trinoCDCRunLease) confirmAcquired(ctx context.Context, sent leaseInstant) (bool, error) {
	if l.checkMoved {
		expiresIn, err := l.movedLockExpiresIn(ctx)
		if isTrinoMissingObject(err) {
			return false, nil
		}
		if err != nil {
			return false, l.attemptError(ctx, err)
		}
		if expiresIn >= 0 {
			l.expiresIn = expiresIn
			return false, nil
		}
		l.checkMoved = false
	}
	if sent.until(leaseNow()) > l.lostAfter()/2 {
		sent = leaseNow()
		changed, err := l.changedRows(ctx, l.renewSQL())
		if err != nil {
			config.Debug("[TRINO] CDC lease heartbeat failed: %v", err)
			l.acquireErr = err
			return false, ctx.Err()
		}
		if changed == 0 || sent.until(leaseNow()) > l.lostAfter() {
			return false, nil
		}
	}
	l.renewed.Store(&sent)
	return true, nil
}

// movedLockExpiresIn returns the time until the last lock expires that an older version has moved away from this
// lock's name. It is negative if there is none. This run's own lock counts too, because another one may be back
// under the name then. So does a moved lock that is missing by now: it ends in an error.
func (l *trinoCDCRunLease) movedLockExpiresIn(ctx context.Context) (time.Duration, error) {
	return boundedCall(ctx, trinoCDCLeaseStatement, func(ctx context.Context) (time.Duration, error) {
		names, err := l.movedLocks(ctx)
		if err != nil {
			return 0, fmt.Errorf("list moved Trino CDC leases: %w", err)
		}
		latest := time.Duration(-1)
		for _, name := range names {
			_, _, expiresIn, err := l.statusOf(ctx, qualifyTrinoTable(l.catalog, l.schema, name))
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return 0, fmt.Errorf("check moved Trino CDC lease %s: %w", name, err)
			}
			latest = max(latest, expiresIn)
		}
		return latest, nil
	})
}

func (l *trinoCDCRunLease) movedLocks(ctx context.Context) ([]string, error) {
	rows, err := l.d.db.QueryContext(ctx, fmt.Sprintf(
		"SELECT table_name FROM %s.information_schema.tables WHERE table_schema = %s AND (starts_with(table_name, %s) OR starts_with(table_name, %s))",
		quoteIdentifier(l.catalog), escapeString(l.schema), escapeString(l.name+"_expired_"), escapeString(l.name+"_released_"),
	))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// abandonAcquire frees a lock whose acquisition ended in an error although Trino may have executed it, so the
// next run does not have to wait until it expires.
func (l *trinoCDCRunLease) abandonAcquire() {
	if !l.maybeHeld {
		return
	}
	if l.checkMoved {
		if expiresIn, err := l.movedLockExpiresIn(context.Background()); err != nil || expiresIn >= 0 {
			// The lock has to outlive the one that was moved away.
			config.Debug("[TRINO] Leaving CDC lease %s to expire: %v", l.fqn(), err)
			return
		}
	}
	if _, err := l.free(); err != nil {
		config.Debug("[TRINO] Could not free CDC lease %s: %v", l.fqn(), err)
	}
}

// takeoverSQL makes this run the owner if the heartbeat has expired. Locks of versions that insert a row for
// each heartbeat are reduced to the newest row.
func (l *trinoCDCRunLease) takeoverSQL(onlyFree bool) string {
	condition := ""
	if onlyFree {
		condition = fmt.Sprintf(" AND MAX_BY(%s, %s) = %s", quoteIdentifier("owner"), quoteIdentifier("heartbeat"), escapeString(trinoCDCLeaseFreeOwner))
	}
	return fmt.Sprintf(
		`MERGE INTO %[1]s AS t
USING (SELECT MAX(%[3]s) AS last FROM %[1]s HAVING date_diff('millisecond', MAX(%[3]s), CURRENT_TIMESTAMP) > %[4]d%[7]s) AS s
ON t.%[3]s <= s.last
WHEN MATCHED AND t.%[3]s = s.last THEN UPDATE SET %[2]s = %[5]s, %[3]s = %[6]s
WHEN MATCHED THEN DELETE`,
		l.fqn(),
		quoteIdentifier("owner"),
		quoteIdentifier("heartbeat"),
		trinoCDCLeaseGrace.Milliseconds(),
		escapeString(l.token),
		l.heartbeatSQL(),
		condition,
	)
}

func (l *trinoCDCRunLease) renewSQL() string {
	return fmt.Sprintf(
		"UPDATE %s SET %s = %s WHERE %s = %s",
		l.fqn(), quoteIdentifier("heartbeat"), l.heartbeatSQL(), quoteIdentifier("owner"), escapeString(l.token),
	)
}

// free expires the lock for the next run and reports whether this run was still its owner. The owner changes
// too, so that a heartbeat that is still on its way does not renew the lock.
func (l *trinoCDCRunLease) free() (bool, error) {
	freeSQL := fmt.Sprintf(
		"UPDATE %[1]s SET %[2]s = %[3]s, %[4]s = CURRENT_TIMESTAMP - INTERVAL '1' DAY WHERE %[2]s = %[5]s",
		l.fqn(), quoteIdentifier("owner"), escapeString(trinoCDCLeaseFreeOwner), quoteIdentifier("heartbeat"), escapeString(l.token),
	)
	return boundedCall(context.Background(), trinoCDCLeaseStatement, func(ctx context.Context) (bool, error) {
		for wait := 100 * time.Millisecond; ; wait = min(2*wait, trinoCDCLeaseRetry) {
			changed, err := l.changedRows(ctx, freeSQL)
			if err == nil || isTrinoMissingObject(err) || isTrinoAccessDenied(err) || isTrinoUnsupportedStatement(err) {
				return changed > 0, err
			}
			if sleepWithContext(ctx, wait) != nil {
				return false, err
			}
		}
	})
}

func isTrinoUnsupportedStatement(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "does not support")
}

// changedRows runs one statement of the lock. If it runs out of time, Trino may still execute it.
func (l *trinoCDCRunLease) changedRows(ctx context.Context, query string) (int64, error) {
	return boundedCall(ctx, trinoCDCLeaseStatement, func(ctx context.Context) (int64, error) {
		result, err := l.d.db.ExecContext(ctx, query)
		if err != nil {
			return 0, err
		}
		return result.RowsAffected()
	})
}

// boundedCall returns when the timeout is over even if call does not. After a timeout, the Trino client tries
// for up to 30 seconds to cancel the query on a server that may not answer.
func boundedCall[T any](ctx context.Context, timeout time.Duration, call func(context.Context) (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	finished := make(chan outcome, 1)
	go func() {
		defer cancel()
		value, err := call(ctx)
		finished <- outcome{value, err}
	}()
	select {
	case out := <-finished:
		if out.err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			out.err = errors.Join(out.err, ctx.Err())
		}
		return out.value, out.err
	case <-ctx.Done():
		select {
		case out := <-finished:
			return out.value, out.err
		default:
			var none T
			return none, ctx.Err()
		}
	}
}

// holderStatus returns the owner and the time until its lock expires, which is negative once it has.
func (l *trinoCDCRunLease) holderStatus(ctx context.Context) (string, time.Duration, error) {
	type status struct {
		owner, heartbeat string
		expiresIn        time.Duration
	}
	s, err := boundedCall(ctx, trinoCDCLeaseStatement, func(ctx context.Context) (s status, err error) {
		s.owner, s.heartbeat, s.expiresIn, err = l.statusOf(ctx, l.fqn())
		return s, err
	})
	if err == nil && s.heartbeat != l.lastSeen {
		l.lastSeen = s.heartbeat
		l.unchanged = time.Now()
	}
	return s.owner, s.expiresIn, err
}

func (l *trinoCDCRunLease) statusOf(ctx context.Context, fqn string) (string, string, time.Duration, error) {
	query := fmt.Sprintf(
		`SELECT MAX_BY(%[1]s, %[2]s), CAST(MAX(%[2]s) AS VARCHAR), date_diff('millisecond', MAX(%[2]s), CURRENT_TIMESTAMP) FROM %[3]s`,
		quoteIdentifier("owner"),
		quoteIdentifier("heartbeat"),
		fqn,
	)
	var owner, heartbeat sql.NullString
	var age sql.NullInt64
	if err := l.d.db.QueryRowContext(ctx, query).Scan(&owner, &heartbeat, &age); err != nil {
		return "", "", 0, err
	}
	if !owner.Valid || !age.Valid {
		return "", "", 0, sql.ErrNoRows
	}
	return owner.String, heartbeat.String, trinoCDCLeaseGrace - time.Duration(age.Int64)*time.Millisecond, nil
}

func (l *trinoCDCRunLease) monitor() {
	defer close(l.stopped)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-l.stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	sinceTrim := 0
	wait := l.heartbeatIv - l.sinceRenewal()
	for {
		select {
		case <-l.stop:
			return
		case <-time.After(max(wait, 0)):
		}
		left := l.lostAfter() - l.sinceRenewal()
		if left < 0 {
			l.markOverdue()
			return
		}
		sent := leaseNow()
		changed, err := boundedCall(ctx, min(trinoCDCLeaseStatement, left+time.Millisecond), func(ctx context.Context) (int64, error) {
			return l.changedRows(ctx, l.renewSQL())
		})
		if l.stopping.Load() {
			return
		}
		switch {
		case err != nil && isTrinoMissingObject(err):
			l.markLost(errors.New("the lock table no longer exists; do not delete tables in " + trinoCDCLeaseSchema + " while a run is active, then run the same command again"))
			return
		case err != nil:
			l.mu.Lock()
			l.lastErr = err
			l.mu.Unlock()
			config.Debug("[TRINO] CDC lease heartbeat failed: %v", err)
		}
		if l.renewalOverdue() {
			l.markOverdue()
			return
		}
		if err != nil {
			wait = min(l.retryIv, l.lostAfter()-l.sinceRenewal()+time.Millisecond)
			continue
		}
		if changed == 0 {
			l.markLost(errors.New("another run took it over; make sure that only one run writes to the same target at a time, then run the same command again"))
			return
		}
		l.renewed.Store(&sent)
		// Tidying up must leave enough time for a heartbeat that fails and a second one.
		budget := l.lostAfter() - l.sinceRenewal() - 2*trinoCDCLeaseStatement - l.retryIv
		if sinceTrim++; sinceTrim >= l.trimEvery && budget > 0 {
			sinceTrim = 0
			l.trim(ctx, budget)
		}
		wait = l.heartbeatIv - l.sinceRenewal()
	}
}

// trim keeps the lock table small during a long run, because each heartbeat has to read all of it.
func (l *trinoCDCRunLease) trim(ctx context.Context, timeout time.Duration) {
	_, _ = boundedCall(ctx, timeout, func(ctx context.Context) (struct{}, error) {
		if l.d.trimBookkeepingTable(ctx, l.catalog, l.fqn(), l.trimKeep, !l.propertySet.Load()) {
			l.propertySet.Store(true)
		}
		return struct{}{}, nil
	})
}

// trimBookkeepingTable merges the small files that Iceberg adds for every change to a lock or journal table, and
// removes old snapshots and metadata files. Recent snapshots stay, because another run may be reading them. All of
// it is optional: a failure only leaves the table larger until the next attempt. It reports whether setProperties
// was done.
func (d *TrinoDestination) trimBookkeepingTable(ctx context.Context, catalog, fqn string, keep time.Duration, setProperties bool) bool {
	exec := func(query string, args ...any) bool {
		_, err := d.db.ExecContext(ctx, query, args...)
		if err != nil {
			config.Debug("[TRINO] Could not trim %s: %v", fqn, err)
		}
		return err == nil
	}
	propertiesSet := setProperties &&
		exec("ALTER TABLE "+fqn+" SET PROPERTIES delete_after_commit_enabled = true, max_previous_versions = 20")
	exec("ALTER TABLE " + fqn + " EXECUTE optimize")
	exec(
		fmt.Sprintf("ALTER TABLE %s EXECUTE expire_snapshots(retention_threshold => '%ds')", fqn, int64(keep.Seconds())),
		sql.Named("X-Trino-Session", catalog+".expire_snapshots_min_retention=0s"),
	)
	return propertiesSet
}

func (l *trinoCDCRunLease) markOverdue() {
	l.mu.Lock()
	lastErr := l.lastErr
	l.mu.Unlock()
	reason := fmt.Sprintf("it could not be renewed in time, because Trino confirmed no heartbeat for %s", l.lostAfter())
	if lastErr != nil {
		reason += fmt.Sprintf(" (last error: %v)", lastErr)
	}
	l.markLost(errors.New(reason + "; Trino was overloaded or unreachable, or this process was paused. Run the same command again to continue. If this keeps happening, reduce the load on Trino or give it more resources"))
}

func (l *trinoCDCRunLease) markLost(cause error) {
	l.doneOnce.Do(func() {
		l.mu.Lock()
		if l.notRunLoss {
			l.err = fmt.Errorf("trino %s %s lost: %w", l.label, l.fqn(), cause)
		} else {
			l.err = errors.Join(source.ErrConnectorLeaseLost, fmt.Errorf("trino CDC run lease lost: %w", cause))
		}
		l.mu.Unlock()
		close(l.done)
	})
}

func (l *trinoCDCRunLease) lostAfter() time.Duration { return l.ttl / 2 }

func (l *trinoCDCRunLease) sinceRenewal() time.Duration {
	return l.renewed.Load().until(leaseNow())
}

func (l *trinoCDCRunLease) renewalOverdue() bool {
	return l.sinceRenewal() > l.lostAfter()
}

func (l *trinoCDCRunLease) Done() <-chan struct{} {
	if !l.stopping.Load() && l.renewalOverdue() {
		l.markOverdue()
	}
	return l.done
}

func (l *trinoCDCRunLease) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

func (l *trinoCDCRunLease) Release() error {
	l.releaseOnce.Do(func() {
		l.stopping.Store(true)
		close(l.stop)
		<-l.stopped
		owned, err := l.free()
		if l.Err() != nil {
			// The loss is already reported.
			return
		}
		switch {
		case err != nil && !isTrinoMissingObject(err):
			l.releaseErr = fmt.Errorf("release Trino %s: %w; the next run can start once the lock expires, at most %s from now", l.label, err, l.ttl)
		case err != nil || !owned:
			l.releaseErr = fmt.Errorf("release Trino %s: the lock was not owned during release", l.label)
		}
	})
	return l.releaseErr
}
