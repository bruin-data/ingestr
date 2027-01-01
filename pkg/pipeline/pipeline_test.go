package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	internalregistry "github.com/bruin-data/ingestr/internal/registry"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/destination/duckdb"
	"github.com/bruin-data/ingestr/pkg/destination/hubspot"
	icebergdest "github.com/bruin-data/ingestr/pkg/destination/iceberg"
	"github.com/bruin-data/ingestr/pkg/destination/mssql"
	postgresdest "github.com/bruin-data/ingestr/pkg/destination/postgres"
	"github.com/bruin-data/ingestr/pkg/destination/redshift"
	"github.com/bruin-data/ingestr/pkg/destination/salesforce"
	snowflakedest "github.com/bruin-data/ingestr/pkg/destination/snowflake"
	_ "github.com/bruin-data/ingestr/pkg/destination/sqlite"
	"github.com/bruin-data/ingestr/pkg/destination/starrocks"
	"github.com/bruin-data/ingestr/pkg/naming"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/bruin-data/ingestr/pkg/source"
	_ "github.com/bruin-data/ingestr/pkg/source/mongodb"
	_ "github.com/bruin-data/ingestr/pkg/source/postgres_cdc"
	"github.com/bruin-data/ingestr/pkg/tablename"
	"github.com/bruin-data/ingestr/pkg/transformer"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

type mockDestination struct {
	destination.Destination
	tableSchema *schema.TableSchema
	scheme      string
}

type atomicTruncateInsertMockDestination struct {
	mockDestination
}

func (*atomicTruncateInsertMockDestination) TruncateInsertFromStaging(context.Context, destination.TruncateInsertFromStagingOptions) error {
	return nil
}

type mockConnectorLease struct {
	done chan struct{}
	err  error
}

type preflightTimingSource struct {
	connected bool
	closed    bool
	prepared  bool
}

func (s *preflightTimingSource) Schemes() []string { return []string{"postgres+cdc"} }
func (s *preflightTimingSource) Connect(context.Context, string) error {
	s.connected = true
	return nil
}

func (s *preflightTimingSource) Close(ctx context.Context) error {
	s.closed = true
	if ctx.Err() != nil {
		return fmt.Errorf("close received cancelled context: %w", ctx.Err())
	}
	return nil
}

func (s *preflightTimingSource) GetTable(context.Context, source.TableRequest) (source.SourceTable, error) {
	return nil, errors.New("GetTable must not be called after preflight failure")
}
func (s *preflightTimingSource) HandlesIncrementality() bool { return false }
func (s *preflightTimingSource) ConnectorIdentity(context.Context) (source.ConnectorIdentity, error) {
	return source.ConnectorIdentity{Database: "db", Connector: "connector"}, nil
}

func (s *preflightTimingSource) ValidateConnectorPreflight(context.Context, source.ConnectorPreflightOptions) error {
	return errors.New("PostgreSQL 14 or newer is required")
}

func (s *preflightTimingSource) PrepareConnector(context.Context) error {
	s.prepared = true
	return nil
}

type preflightTimingDestination struct {
	mockDestination
	connected bool
}

func (d *preflightTimingDestination) Connect(context.Context, string) error {
	d.connected = true
	return nil
}

type postgresCDCAdmissionSource struct {
	preflightTimingSource
}

func (s *postgresCDCAdmissionSource) ValidateConnectorPreflight(context.Context, source.ConnectorPreflightOptions) error {
	return nil
}

type postgresCDCAdmissionDestination struct {
	mockDestination
	connected bool
	closed    bool
}

type postgresCDCTargetValidationDestination struct {
	mockManagedCDCStateDestination
	connected bool
	closed    bool
	target    string
}

type invalidStrategyTimingSource struct {
	connectCalls   int
	prepareCalls   int
	leaseCalls     int
	getTableCalls  int
	getTablesCalls int
}

func (s *invalidStrategyTimingSource) Schemes() []string { return []string{"postgres+cdc"} }

func (s *invalidStrategyTimingSource) Connect(context.Context, string) error {
	s.connectCalls++
	return nil
}

func (s *invalidStrategyTimingSource) Close(context.Context) error { return nil }

func (s *invalidStrategyTimingSource) GetTable(context.Context, source.TableRequest) (source.SourceTable, error) {
	s.getTableCalls++
	return nil, errors.New("GetTable must not run for an invalid PostgreSQL CDC strategy")
}

func (s *invalidStrategyTimingSource) HandlesIncrementality() bool { return true }

func (s *invalidStrategyTimingSource) ConnectorIdentity(context.Context) (source.ConnectorIdentity, error) {
	return source.ConnectorIdentity{Database: "db", Connector: "connector"}, nil
}

func (s *invalidStrategyTimingSource) PrepareConnector(context.Context) error {
	s.prepareCalls++
	return nil
}

func (s *invalidStrategyTimingSource) AcquireConnectorLease(context.Context, source.ConnectorLeaseOptions) (source.ConnectorLease, error) {
	s.leaseCalls++
	return &mockConnectorLease{done: make(chan struct{})}, nil
}

func (s *invalidStrategyTimingSource) IsMultiTable() bool { return true }

func (s *invalidStrategyTimingSource) GetTables(context.Context) ([]source.SourceTableInfo, error) {
	s.getTablesCalls++
	return nil, errors.New("GetTables must not run for an invalid PostgreSQL CDC strategy")
}

func (s *invalidStrategyTimingSource) ReadAll(context.Context, source.MultiTableReadOptions) (<-chan source.RecordBatchResult, error) {
	return nil, errors.New("ReadAll must not run for an invalid PostgreSQL CDC strategy")
}

type invalidStrategyTimingDestination struct {
	mockManagedCDCStateDestination
	connectCalls     int
	prepareCalls     int
	stateWriteCalls  int
	stateLoadCalls   int
	targetClaimCalls int
}

func (d *invalidStrategyTimingDestination) Connect(context.Context, string) error {
	d.connectCalls++
	return nil
}

func (d *invalidStrategyTimingDestination) PrepareTable(context.Context, destination.PrepareOptions) error {
	d.prepareCalls++
	return nil
}

func (d *invalidStrategyTimingDestination) WriteCDCState(context.Context, <-chan source.RecordBatchResult, destination.WriteOptions) error {
	d.stateWriteCalls++
	return nil
}

func (d *invalidStrategyTimingDestination) LoadCDCState(context.Context, string, string) ([]destination.CDCStateEntry, error) {
	d.stateLoadCalls++
	return nil, nil
}

func (d *invalidStrategyTimingDestination) ClaimCDCTarget(context.Context, string, destination.CDCTargetClaim) error {
	d.targetClaimCalls++
	return nil
}

func (d *postgresCDCTargetValidationDestination) Connect(context.Context, string) error {
	d.connected = true
	return nil
}

func (d *postgresCDCTargetValidationDestination) Close(context.Context) error {
	d.closed = true
	return nil
}

func (d *postgresCDCTargetValidationDestination) ValidateManagedCDCTarget(_ context.Context, table string) error {
	d.target = table
	return errors.New("compatibility level 120 does not support OPENJSON")
}

func (d *postgresCDCAdmissionDestination) Connect(context.Context, string) error {
	d.connected = true
	return nil
}

func (d *postgresCDCAdmissionDestination) Close(context.Context) error {
	d.closed = true
	return nil
}

func TestSourcePreflightRunsBeforeDestinationAndMutatingPreparation(t *testing.T) {
	oldSource, err := internalregistry.Default.GetSourceConstructor("postgres+cdc")
	require.NoError(t, err)
	defer internalregistry.Default.RegisterSource([]string{"postgres+cdc"}, oldSource)

	src := &preflightTimingSource{}
	dest := &preflightTimingDestination{}
	internalregistry.Default.RegisterSource([]string{"postgres+cdc"}, func() interface{} { return src })
	internalregistry.Default.RegisterDestination([]string{"preflight-dest"}, func() interface{} { return dest })

	cfg := config.DefaultConfig()
	cfg.SourceURI = "postgres+cdc://source/db?mode=batch"
	cfg.DestURI = "preflight-dest://destination/db"
	cfg.SourceTable = "public.items"
	cfg.DestTable = "raw.items"

	err = New(cfg).Run(context.Background())
	require.ErrorContains(t, err, "source connector preflight failed")
	require.True(t, src.connected)
	require.True(t, src.closed)
	require.False(t, src.prepared, "publication preparation ran before preflight")
	require.False(t, dest.connected, "destination connected before source preflight")
}

func TestRemovedTruncateInsertIsRejectedBeforeConnectorLookup(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.SourceURI = "unregistered-source://source/db"
	cfg.DestURI = "unregistered-destination://destination/db"
	cfg.SourceTable = "public.items"
	cfg.DestTable = "raw.items"
	cfg.IncrementalStrategy = config.IncrementalStrategy("truncate+insert")

	err := New(cfg).Run(t.Context())
	require.ErrorContains(t, err, "incremental-strategy")
	require.ErrorContains(t, err, `"truncate+insert" has been removed; use "replace"`)
	require.NotContains(t, err.Error(), "failed to get source")
}

func TestPostgresCDCRejectsUnsupportedStrategiesBeforeConnectorAndStateWork(t *testing.T) {
	oldSource, err := internalregistry.Default.GetSourceConstructor("postgres+cdc")
	require.NoError(t, err)
	defer internalregistry.Default.RegisterSource([]string{"postgres+cdc"}, oldSource)

	tests := []struct {
		name        string
		strategy    config.IncrementalStrategy
		sourceTable string
		explicit    bool
	}{
		{name: "single table explicit delete insert", strategy: config.StrategyDeleteInsert, sourceTable: "public.items", explicit: true},
		{name: "single table effective scd2", strategy: config.StrategySCD2, sourceTable: "public.items"},
		{name: "multi table effective delete insert", strategy: config.StrategyDeleteInsert},
		{name: "multi table explicit scd2", strategy: config.StrategySCD2, explicit: true},
		{name: "single table removed truncate insert", strategy: config.IncrementalStrategy("truncate+insert"), sourceTable: "public.items", explicit: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := &invalidStrategyTimingSource{}
			dest := &invalidStrategyTimingDestination{}
			sourceFactoryCalls := 0
			destinationFactoryCalls := 0
			internalregistry.Default.RegisterSource([]string{"postgres+cdc"}, func() interface{} {
				sourceFactoryCalls++
				return src
			})
			internalregistry.Default.RegisterDestination([]string{"invalid-strategy-timing"}, func() interface{} {
				destinationFactoryCalls++
				return dest
			})

			cfg := config.DefaultConfig()
			cfg.SourceURI = "postgres+cdc://source/db?mode=batch"
			cfg.DestURI = "invalid-strategy-timing://destination/db"
			cfg.SourceTable = tt.sourceTable
			cfg.DestTable = "raw.items"
			cfg.IncrementalStrategy = tt.strategy
			cfg.IncrementalStrategyExplicit = tt.explicit

			err := New(cfg).Run(t.Context())
			require.ErrorContains(t, err, `incremental-strategy`)
			require.ErrorContains(t, err, string(tt.strategy))
			require.Zero(t, sourceFactoryCalls)
			require.Zero(t, destinationFactoryCalls)
			require.Zero(t, src.connectCalls)
			require.Zero(t, src.prepareCalls, "connector publication preparation ran for an invalid strategy")
			require.Zero(t, src.leaseCalls, "connector lease was acquired for an invalid strategy")
			require.Zero(t, src.getTableCalls)
			require.Zero(t, src.getTablesCalls)
			require.Zero(t, dest.connectCalls)
			require.Zero(t, dest.prepareCalls, "managed state tables were prepared for an invalid strategy")
			require.Zero(t, dest.stateWriteCalls, "managed state was written for an invalid strategy")
			require.Zero(t, dest.stateLoadCalls, "predecessor state adoption was probed for an invalid strategy")
			require.Zero(t, dest.targetClaimCalls, "destination target was claimed for an invalid strategy")
		})
	}
}

func TestPostgresCDCManagedStrategyDefaultsRemainValid(t *testing.T) {
	tests := []struct {
		name        string
		strategy    config.IncrementalStrategy
		explicit    bool
		fullRefresh bool
	}{
		{name: "default replace rewrites to merge", strategy: config.StrategyReplace},
		{name: "empty strategy resolves later"},
		{name: "explicit replace rewrites to merge", strategy: config.StrategyReplace, explicit: true},
		{name: "full refresh overrides scd2 with replace", strategy: config.StrategySCD2, explicit: true, fullRefresh: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.SourceURI = "postgres+cdc://source/db?mode=batch"
			cfg.IncrementalStrategy = tt.strategy
			cfg.IncrementalStrategyExplicit = tt.explicit
			cfg.FullRefresh = tt.fullRefresh
			require.NoError(t, validateManagedChangeConfig(cfg))
		})
	}
}

func TestMySQLCDCRejectsNonMergeIncrementalStrategies(t *testing.T) {
	for _, strategy := range []config.IncrementalStrategy{
		config.StrategyAppend,
		config.StrategyDeleteInsert,
		config.StrategySCD2,
	} {
		t.Run(string(strategy), func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.SourceURI = "mysql+cdc://source/app"
			cfg.IncrementalStrategy = strategy
			err := validateManagedChangeConfig(cfg)
			require.ErrorContains(t, err, "not supported for MySQL CDC")
		})
	}

	for _, strategy := range []config.IncrementalStrategy{"", config.StrategyMerge, config.StrategyReplace} {
		cfg := config.DefaultConfig()
		cfg.SourceURI = "mysql+cdc://source/app"
		cfg.IncrementalStrategy = strategy
		require.NoError(t, validateManagedChangeConfig(cfg))
	}
}

func TestMSSQLCDCRejectsNonMergeIncrementalStrategies(t *testing.T) {
	for _, strategy := range []config.IncrementalStrategy{
		config.StrategyAppend,
		config.StrategyDeleteInsert,
		config.StrategySCD2,
	} {
		t.Run(string(strategy), func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.SourceURI = "mssql+cdc://source/app"
			cfg.IncrementalStrategy = strategy
			err := validateManagedChangeConfig(cfg)
			require.ErrorContains(t, err, "not supported for SQL Server CDC")
		})
	}

	for _, strategy := range []config.IncrementalStrategy{"", config.StrategyMerge, config.StrategyReplace} {
		cfg := config.DefaultConfig()
		cfg.SourceURI = "mssql+cdc://source/app"
		cfg.IncrementalStrategy = strategy
		require.NoError(t, validateManagedChangeConfig(cfg))
	}

	cfg := config.DefaultConfig()
	cfg.SourceURI = "sqlserver+cdc://source/app"
	cfg.IncrementalStrategy = config.StrategySCD2
	cfg.FullRefresh = true
	require.NoError(t, validateManagedChangeConfig(cfg), "full refresh bypasses CDC strategy limits like the peers")
}

func TestMSSQLCDCRejectsSQLLimit(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.SourceURI = "mssql+cdc://source/app"
	cfg.SQLLimit = 10
	err := validateManagedChangeConfig(cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sql-limit")

	cfg.SQLLimit = 0
	require.NoError(t, validateManagedChangeConfig(cfg))
}

func TestMySQLCDCRejectsUnsafeMetadataTransforms(t *testing.T) {
	tests := []struct {
		name  string
		apply func(*config.IngestConfig)
		field string
	}{
		{name: "exclude metadata", apply: func(cfg *config.IngestConfig) { cfg.SQLExcludeColumns = []string{"_cdc_lsn"} }, field: "sql-exclude-columns"},
		{name: "mask metadata", apply: func(cfg *config.IngestConfig) { cfg.Mask = []string{"_cdc_deleted:redact"} }, field: "mask"},
		{name: "override metadata", apply: func(cfg *config.IngestConfig) { cfg.Columns = "_cdc_lsn:string" }, field: "columns"},
		{name: "rename to metadata", apply: func(cfg *config.IngestConfig) { cfg.Columns = "_cdc_lsn::source_lsn" }, field: "columns"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.SourceURI = "mysql+cdc://source/app"
			cfg.SourceTable = "items"
			tt.apply(cfg)
			err := validateManagedChangeConfig(cfg)
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.field)
		})
	}
}

func TestMySQLCDCMultiTableRejectsBypassedTransforms(t *testing.T) {
	for _, apply := range []func(*config.IngestConfig){
		func(cfg *config.IngestConfig) { cfg.SQLExcludeColumns = []string{"secret"} },
		func(cfg *config.IngestConfig) { cfg.Mask = []string{"secret:redact"} },
		func(cfg *config.IngestConfig) { cfg.Columns = "secret:string" },
	} {
		cfg := config.DefaultConfig()
		cfg.SourceURI = "mysql+cdc://source/app"
		apply(cfg)
		require.ErrorContains(t, validateManagedChangeConfig(cfg), "multi-table MySQL CDC")
	}
}

type mysqlIdentitySource struct {
	source.Source
	identity string
	database string
}

func (s *mysqlIdentitySource) MySQLServerIdentity() string { return s.identity }
func (s *mysqlIdentitySource) MySQLDatabaseName() string   { return s.database }

type mysqlIdentityDestination struct {
	mockDestination
	identity string
	database string
	flavor   string
}

func (d *mysqlIdentityDestination) MySQLServerIdentity() string { return d.identity }
func (d *mysqlIdentityDestination) MySQLDatabaseName() string   { return d.database }
func (d *mysqlIdentityDestination) MySQLServerFlavor() string   { return d.flavor }

func TestMySQLCDCRejectsSourceToSameTable(t *testing.T) {
	src := &mysqlIdentitySource{identity: "mysql:server-a", database: "app"}
	dest := &mysqlIdentityDestination{mockDestination: mockDestination{scheme: "mysql"}, identity: "mysql:server-a", database: "app"}
	cfg := config.DefaultConfig()
	cfg.SourceURI = "mysql+cdc://source/app"
	cfg.SourceTable = "items"
	cfg.DestTable = "items"
	require.ErrorContains(t, validateMySQLCDCSourceDestination(cfg, src, dest), "same physical table")

	cfg.DestTable = "archive.items"
	require.NoError(t, validateMySQLCDCSourceDestination(cfg, src, dest))

	cfg.SourceTable = ""
	cfg.SourceURI = "mysql+cdc://source/app?dest_schema=app"
	require.ErrorContains(t, validateMySQLCDCSourceDestination(cfg, src, dest), "same server and database")
}

func TestMySQLCDCDestinationWithoutIdentity(t *testing.T) {
	src := &mysqlIdentitySource{identity: "mysql:server-a", database: "app"}
	cfg := config.DefaultConfig()
	cfg.SourceURI = "mysql+cdc://source/app"
	cfg.SourceTable = "items"

	differentFlavor := &mysqlIdentityDestination{mockDestination: mockDestination{scheme: "mariadb"}, database: "app", flavor: "mariadb"}
	require.NoError(t, validateMySQLCDCSourceDestination(cfg, src, differentFlavor))

	sameFlavor := &mysqlIdentityDestination{mockDestination: mockDestination{scheme: "mysql"}, database: "app", flavor: "mysql"}
	require.ErrorContains(t, validateMySQLCDCSourceDestination(cfg, src, sameFlavor), "verifiable MySQL server identity")

	unknownFlavor := &mysqlIdentityDestination{mockDestination: mockDestination{scheme: "mysql"}, database: "app"}
	require.ErrorContains(t, validateMySQLCDCSourceDestination(cfg, src, unknownFlavor), "verifiable MySQL server identity")

	// Destinations that are not MySQL-family servers can never be the CDC
	// source server, so they need no identity.
	for _, scheme := range []string{"duckdb", "postgres", "bigquery"} {
		require.NoError(t, validateMySQLCDCSourceDestination(cfg, src, &mockDestination{scheme: scheme}), scheme)
	}
	for _, scheme := range []string{"mysql", "mysql+pymysql", "mariadb"} {
		require.ErrorContains(t, validateMySQLCDCSourceDestination(cfg, src, &mockDestination{scheme: scheme}),
			"verifiable MySQL server identity", scheme)
	}
}

// captureWarnings redirects user-facing output into a buffer for the duration
// of the test and returns it.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	previousStdout, previousStderr, previousMode := output.Current()
	t.Cleanup(func() { output.Init(previousStdout, previousStderr, previousMode) })
	var captured bytes.Buffer
	output.Init(&captured, &bytes.Buffer{}, output.ModeText)
	return &captured
}

func TestWarnUnserializedCDCRuns(t *testing.T) {
	required := &serializedCDCRunsDestination{mockDestination: mockDestination{scheme: "unenforced-key-dest"}}
	leased := &leasedSerializedCDCRunsDestination{
		serializedCDCRunsDestination: serializedCDCRunsDestination{mockDestination: mockDestination{scheme: "leased-dest"}},
	}
	ordinary := &mockDestination{scheme: "ordinary-dest"}

	tests := []struct {
		name        string
		sourceURI   string
		dest        destination.Destination
		fullRefresh bool
		wantWarning bool
	}{
		{name: "PostgreSQL CDC has a source lease", sourceURI: "postgres+cdc://source/db", dest: required},
		{name: "PostgreSQL alias has a source lease", sourceURI: "postgresql+cdc://source/db", dest: required},
		{name: "MySQL CDC can use a destination lease", sourceURI: "mysql+cdc://source/db", dest: leased},
		{name: "MySQL CDC without a destination lease fails hard elsewhere", sourceURI: "mysql+cdc://source/db", dest: required},
		{name: "MongoDB CDC has no managed lease", sourceURI: "mongodb+cdc://source/db", dest: required, wantWarning: true},
		{name: "SQL Server CDC has no managed lease", sourceURI: "mssql+cdc://source/db", dest: required, wantWarning: true},
		{name: "SQL Server change tracking has no managed lease", sourceURI: "mssql+ct://source/db", dest: required, wantWarning: true},
		{name: "Vitess CDC has no managed lease", sourceURI: "vitess+cdc://source/db", dest: required, wantWarning: true},
		{name: "PlanetScale CDC has no managed lease", sourceURI: "ps_mysql+cdc://source/db", dest: required, wantWarning: true},
		{name: "full refresh does not merge concurrent CDC changes", sourceURI: "mongodb+cdc://source/db", dest: required, fullRefresh: true},
		{name: "ordinary source is unaffected", sourceURI: "postgres://source/db", dest: required},
		{name: "destination with enforced keys is unaffected", sourceURI: "mongodb+cdc://source/db", dest: ordinary},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warnings := captureWarnings(t)

			cfg := config.DefaultConfig()
			cfg.SourceURI = tt.sourceURI
			cfg.FullRefresh = tt.fullRefresh
			warnUnserializedCDCRuns(cfg, tt.dest)

			if tt.wantWarning {
				require.Contains(t, warnings.String(), "does not enforce primary-key uniqueness")
				require.Contains(t, warnings.String(), "no pipeline-managed run lease")
				require.Contains(t, warnings.String(), "https://github.com/bruin-data/ingestr/issues/1190")
				return
			}
			require.Empty(t, warnings.String())
		})
	}
}

func TestUnserializedCDCWarnsAndProceeds(t *testing.T) {
	oldSource, err := internalregistry.Default.GetSourceConstructor("mongodb+cdc")
	require.NoError(t, err)
	defer internalregistry.Default.RegisterSource([]string{"mongodb+cdc"}, oldSource)

	src := &unserializedCDCAdmissionSource{}
	dest := &unserializedCDCAdmissionDestination{
		serializedCDCRunsDestination: serializedCDCRunsDestination{mockDestination: mockDestination{scheme: "unenforced-key-dest"}},
	}
	internalregistry.Default.RegisterSource([]string{"mongodb+cdc"}, func() interface{} { return src })
	internalregistry.Default.RegisterDestination([]string{"unenforced-key-dest"}, func() interface{} { return dest })

	warnings := captureWarnings(t)

	cfg := config.DefaultConfig()
	cfg.SourceURI = "mongodb+cdc://source/db"
	cfg.DestURI = "unenforced-key-dest://destination/db"
	cfg.SourceTable = "app.items"
	cfg.DestTable = "raw.items"

	err = New(cfg).Run(t.Context())
	require.ErrorContains(t, err, "halted after CDC serialization admission")
	require.Contains(t, warnings.String(), "does not enforce primary-key uniqueness")
	require.Contains(t, warnings.String(), "https://github.com/bruin-data/ingestr/issues/1190")
	require.True(t, src.connected)
	require.True(t, src.closed)
	require.True(t, dest.connected)
	require.True(t, dest.closed)
	require.Equal(t, 1, src.getTableCalls)
	require.Zero(t, dest.prepareCalls)
}

func TestPostgresCDCFailsClosedBeforeConnectorPreparationForUnsafeDestination(t *testing.T) {
	oldSource, err := internalregistry.Default.GetSourceConstructor("postgres+cdc")
	require.NoError(t, err)
	defer internalregistry.Default.RegisterSource([]string{"postgres+cdc"}, oldSource)

	src := &postgresCDCAdmissionSource{}
	dest := &postgresCDCAdmissionDestination{mockDestination: mockDestination{scheme: "unsafe-cdc-dest"}}
	internalregistry.Default.RegisterSource([]string{"postgres+cdc"}, func() interface{} { return src })
	internalregistry.Default.RegisterDestination([]string{"unsafe-cdc-dest"}, func() interface{} { return dest })

	cfg := config.DefaultConfig()
	cfg.SourceURI = "postgres+cdc://source/db?mode=batch"
	cfg.DestURI = "unsafe-cdc-dest://destination/db"
	cfg.SourceTable = "public.items"
	cfg.DestTable = "raw.items"

	err = New(cfg).Run(context.Background())
	require.ErrorContains(t, err, "cannot safely run managed CDC")
	require.ErrorContains(t, err, "destination-managed state")
	require.True(t, src.connected)
	require.True(t, src.closed)
	require.True(t, dest.connected)
	require.True(t, dest.closed)
	require.False(t, src.prepared, "connector preparation ran before destination safety validation")
}

func TestPostgresCDCTargetValidationRunsBeforeConnectorPreparation(t *testing.T) {
	oldSource, err := internalregistry.Default.GetSourceConstructor("postgres+cdc")
	require.NoError(t, err)
	defer internalregistry.Default.RegisterSource([]string{"postgres+cdc"}, oldSource)

	src := &postgresCDCAdmissionSource{}
	dest := &postgresCDCTargetValidationDestination{}
	dest.scheme = "target-preflight-dest"
	internalregistry.Default.RegisterSource([]string{"postgres+cdc"}, func() interface{} { return src })
	internalregistry.Default.RegisterDestination([]string{"target-preflight-dest"}, func() interface{} { return dest })

	cfg := config.DefaultConfig()
	cfg.SourceURI = "postgres+cdc://source/db?mode=batch"
	cfg.DestURI = "target-preflight-dest://destination/db"
	cfg.SourceTable = "public.items"
	cfg.DestTable = "legacy.dbo.items"

	err = New(cfg).Run(context.Background())
	require.ErrorContains(t, err, "compatibility level 120")
	require.Equal(t, cfg.DestTable, dest.target)
	require.True(t, dest.connected)
	require.True(t, dest.closed)
	require.False(t, src.prepared, "connector preparation ran before target compatibility validation")
}

func (l *mockConnectorLease) Done() <-chan struct{} { return l.done }
func (l *mockConnectorLease) Err() error            { return l.err }
func (l *mockConnectorLease) Release() error        { return nil }

func TestConnectorLeaseContextCancelsWithLossCause(t *testing.T) {
	loss := errors.New("lease backend terminated")
	lease := &mockConnectorLease{done: make(chan struct{}), err: loss}
	ctx, stop := connectorLeaseContext(context.Background(), lease)
	defer stop()
	close(lease.done)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("lease loss did not cancel pipeline context")
	}
	if !errors.Is(context.Cause(ctx), loss) {
		t.Fatalf("pipeline cancellation cause = %v, want %v", context.Cause(ctx), loss)
	}
	if !errors.Is(context.Cause(ctx), source.ErrConnectorLeaseLost) {
		t.Fatalf("pipeline cancellation cause = %v, want connector lease sentinel", context.Cause(ctx))
	}
}

func TestLeaseLossIsNotReportedAsCancellation(t *testing.T) {
	loss := errors.Join(source.ErrConnectorLeaseLost, errors.New("no heartbeat; run the command again"))
	lease := &mockConnectorLease{done: make(chan struct{}), err: loss}
	close(lease.done)
	cancelled := fmt.Errorf("ingestion failed: %w", context.Canceled)

	err := withLeaseLoss(cancelled, loss)
	require.NotErrorIs(t, err, context.Canceled, "the CLI reports cancellations without a reason")
	require.ErrorIs(t, err, source.ErrConnectorLeaseLost)
	require.ErrorContains(t, err, "no heartbeat; run the command again")
	require.ErrorContains(t, err, "ingestion failed")

	reported := fmt.Errorf("ingestion failed: %w", source.NewConnectorLeaseGuard(lease).Err())
	require.Equal(t, 1, strings.Count(withLeaseLoss(reported, loss).Error(), "no heartbeat"))
	require.Equal(t, 1, strings.Count(reported.Error(), source.ErrConnectorLeaseLost.Error()))

	other := errors.New("source failed")
	require.ErrorIs(t, withLeaseLoss(other, loss), other)
	require.ErrorIs(t, withLeaseLoss(other, loss), loss)
	require.Equal(t, loss.Error(), withLeaseLoss(nil, loss).Error())
	require.Equal(t, cancelled, withLeaseLoss(cancelled, nil), "a run that the user cancels still reports it")
}

func TestConnectorLeaseContextNormalStopLeavesRunContextActive(t *testing.T) {
	lease := &mockConnectorLease{done: make(chan struct{})}
	ctx, stop := connectorLeaseContext(context.Background(), lease)
	stop()
	require.NoError(t, ctx.Err())
	require.NoError(t, context.Cause(ctx))
}

func TestConnectorLeaseContextKeepsGuardAfterParentCancellation(t *testing.T) {
	loss := errors.New("lease backend terminated during shutdown")
	lease := &mockConnectorLease{done: make(chan struct{}), err: loss}
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, stop := connectorLeaseContext(parent, lease)
	defer stop()

	cancelParent()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Nil(t, source.ConnectorLeaseLoss(ctx))

	close(lease.done)
	require.Eventually(t, func() bool {
		return errors.Is(source.ConnectorLeaseLoss(ctx), loss)
	}, time.Second, time.Millisecond)
}

func TestResourceCloseContextDetachesCancellationAndPreservesValues(t *testing.T) {
	type contextKey string
	parent, cancelParent := context.WithCancel(context.WithValue(context.Background(), contextKey("key"), "value"))
	cancelParent()
	ctx, cancel := resourceCloseContext(parent)
	defer cancel()
	require.NoError(t, ctx.Err())
	require.Equal(t, "value", ctx.Value(contextKey("key")))
	_, hasDeadline := ctx.Deadline()
	require.True(t, hasDeadline)
}

func (m *mockDestination) GetTableSchema(_ context.Context, _ string) (*schema.TableSchema, error) {
	return m.tableSchema, nil
}

func (m *mockDestination) GetScheme() string {
	if m.scheme != "" {
		return m.scheme
	}
	return "mock"
}

type mockCDCResumeDestination struct {
	mockDestination
}

func (m *mockCDCResumeDestination) GetMaxCDCLSN(_ context.Context, _ string) (string, error) {
	return "", nil
}

type mockPredicateDestination struct {
	mockDestination
}

func (m *mockPredicateDestination) SupportsIncrementalPredicate() bool {
	return true
}

type mockDeleteInsertPredicateDestination struct {
	mockDestination
}

func (m *mockDeleteInsertPredicateDestination) SupportsDeleteInsertPredicate() bool {
	return true
}

type serializedCDCRunsDestination struct {
	mockDestination
}

func (d *serializedCDCRunsDestination) RequiresSerializedCDCRuns() bool { return true }

type leasedSerializedCDCRunsDestination struct {
	serializedCDCRunsDestination
}

func (d *leasedSerializedCDCRunsDestination) AcquireManagedCDCRunLease(context.Context, string) (source.ConnectorLease, error) {
	return &mockConnectorLease{done: make(chan struct{})}, nil
}

type unserializedCDCAdmissionSource struct {
	connected     bool
	closed        bool
	getTableCalls int
}

func (s *unserializedCDCAdmissionSource) Schemes() []string { return []string{"mongodb+cdc"} }
func (s *unserializedCDCAdmissionSource) Connect(context.Context, string) error {
	s.connected = true
	return nil
}

func (s *unserializedCDCAdmissionSource) Close(context.Context) error {
	s.closed = true
	return nil
}

func (s *unserializedCDCAdmissionSource) GetTable(context.Context, source.TableRequest) (source.SourceTable, error) {
	s.getTableCalls++
	return nil, errors.New("halted after CDC serialization admission")
}
func (s *unserializedCDCAdmissionSource) HandlesIncrementality() bool { return true }

type unserializedCDCAdmissionDestination struct {
	serializedCDCRunsDestination
	connected    bool
	closed       bool
	prepareCalls int
}

func (d *unserializedCDCAdmissionDestination) Connect(context.Context, string) error {
	d.connected = true
	return nil
}

func (d *unserializedCDCAdmissionDestination) Close(context.Context) error {
	d.closed = true
	return nil
}

func (d *unserializedCDCAdmissionDestination) PrepareTable(context.Context, destination.PrepareOptions) error {
	d.prepareCalls++
	return nil
}

type mockManagedCDCStateDestination struct {
	mockCDCResumeDestination
}

func (m *mockManagedCDCStateDestination) SupportsCDCMerge() bool { return true }

func (m *mockManagedCDCStateDestination) SupportsCDCUnchangedCols() bool { return true }

type mockUnsafeToastCDCStateDestination struct {
	mockManagedCDCStateDestination
}

func (m *mockUnsafeToastCDCStateDestination) SupportsCDCUnchangedCols() bool { return false }

func (m *mockManagedCDCStateDestination) CDCTargetIncarnation(_ context.Context, table string) (string, bool, error) {
	return "incarnation:" + table, true, nil
}

type canonicalIdentityDestination struct {
	mockManagedCDCStateDestination
	identity string
	calls    int
	targets  []string
}

func (d *canonicalIdentityDestination) CanonicalCDCTarget(_ context.Context, target string) (string, error) {
	d.calls++
	d.targets = append(d.targets, target)
	if d.identity == "" {
		return strings.ToLower(target), nil
	}
	return d.identity, nil
}

func (d *canonicalIdentityDestination) DestTableName(destSchema, sourceTable string) string {
	return destSchema + "." + strings.ReplaceAll(sourceTable, ".", "_")
}

func (m *mockManagedCDCStateDestination) ClaimCDCTarget(_ context.Context, _ string, _ destination.CDCTargetClaim) error {
	return nil
}

type claimCountingManagedDestination struct {
	mockManagedCDCStateDestination
	claimCalls int
}

func (d *claimCountingManagedDestination) ClaimCDCTarget(_ context.Context, _ string, _ destination.CDCTargetClaim) error {
	d.claimCalls++
	return nil
}

type staticMultiTableSource struct {
	tables []source.SourceTableInfo
}

type emptyInitialManagedDestination struct {
	mockManagedCDCStateDestination
}

func (d *emptyInitialManagedDestination) PrepareTable(context.Context, destination.PrepareOptions) error {
	return nil
}

func (d *emptyInitialManagedDestination) WriteCDCState(_ context.Context, records <-chan source.RecordBatchResult, _ destination.WriteOptions) error {
	for result := range records {
		if result.Batch != nil {
			result.Batch.Release()
		}
		if result.Err != nil {
			return result.Err
		}
	}
	return nil
}

type constantMultiTableNamer struct{}

func (constantMultiTableNamer) DestTableName(string, string) string {
	return "project.landing.shared"
}

type caseFoldingManagedDestination struct {
	mockManagedCDCStateDestination
	owners map[string]string
}

func (d *caseFoldingManagedDestination) DestTableName(destSchema, sourceTable string) string {
	return destSchema + "." + strings.ReplaceAll(sourceTable, ".", "_")
}

func (d *caseFoldingManagedDestination) PrepareTable(context.Context, destination.PrepareOptions) error {
	return nil
}

func (d *caseFoldingManagedDestination) ClaimCDCTarget(_ context.Context, _ string, claim destination.CDCTargetClaim) error {
	target := strings.ToLower(claim.DestinationTable)
	owner := destination.CDCTargetOwnerID(claim.ConnectorID, claim.SourceTable)
	if existing := d.owners[target]; existing != "" && existing != owner {
		return fmt.Errorf("destination table %q is already claimed", target)
	}
	d.owners[target] = owner
	return nil
}

func (s *staticMultiTableSource) Schemes() []string { return []string{"postgres+cdc"} }
func (s *staticMultiTableSource) Connect(context.Context, string) error {
	return nil
}
func (s *staticMultiTableSource) Close(context.Context) error { return nil }
func (s *staticMultiTableSource) GetTable(context.Context, source.TableRequest) (source.SourceTable, error) {
	return nil, errors.New("single-table lookup is not supported")
}
func (s *staticMultiTableSource) HandlesIncrementality() bool { return true }
func (s *staticMultiTableSource) IsMultiTable() bool          { return true }
func (s *staticMultiTableSource) GetTables(context.Context) ([]source.SourceTableInfo, error) {
	return append([]source.SourceTableInfo(nil), s.tables...), nil
}

func (s *staticMultiTableSource) ReadAll(context.Context, source.MultiTableReadOptions) (<-chan source.RecordBatchResult, error) {
	return nil, errors.New("ReadAll must not run after a destination mapping collision")
}

func TestRunMultiTableRejectsDestinationCollisionBeforeClaim(t *testing.T) {
	tables := []source.SourceTableInfo{
		{Name: "a.b_c", DestSchema: "landing", Schema: &schema.TableSchema{}},
		{Name: "a_b.c", DestSchema: "landing", Schema: &schema.TableSchema{}},
	}
	dest := &claimCountingManagedDestination{}
	cfg := config.DefaultConfig()
	cfg.SourceURI = "postgres+cdc://source/db"
	cfg.NoLoadTimestamp = true
	cfg.Progress = config.ProgressLog
	p := &Pipeline{config: cfg, dest: dest, cdcConnectorID: "connector"}

	err := p.runMultiTable(t.Context(), &staticMultiTableSource{tables: tables})
	require.ErrorContains(t, err, "multi-table destination collision")
	require.ErrorContains(t, err, "a.b_c")
	require.ErrorContains(t, err, "a_b.c")
	require.ErrorContains(t, err, "landing.a_b_c")
	require.Zero(t, dest.claimCalls, "collision was detected after a durable target claim")
}

func TestRunMultiTableTableNamingRejectsBasenameCollision(t *testing.T) {
	// These names cannot collide under the default schema_table mode
	// (landing.foo_orders vs landing.bar_orders), so a collision here proves
	// --cdc-table-naming=table reached the pipeline's name resolution.
	tables := []source.SourceTableInfo{
		{Name: "foo.orders", DestSchema: "landing", Schema: &schema.TableSchema{}},
		{Name: "bar.orders", DestSchema: "landing", Schema: &schema.TableSchema{}},
	}
	dest := &claimCountingManagedDestination{}
	cfg := config.DefaultConfig()
	cfg.SourceURI = "postgres+cdc://source/db"
	cfg.CDCTableNaming = config.TableNamingTable
	cfg.NoLoadTimestamp = true
	cfg.Progress = config.ProgressLog
	p := &Pipeline{config: cfg, dest: dest, cdcConnectorID: "connector"}

	err := p.runMultiTable(t.Context(), &staticMultiTableSource{tables: tables})
	require.ErrorContains(t, err, "multi-table destination collision")
	require.ErrorContains(t, err, "landing.orders")
	require.Zero(t, dest.claimCalls, "collision was detected after a durable target claim")
}

func TestRunMultiTableStreamingPostgresCDCDoesNotExitOnEmptyInitialTableSet(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.SourceURI = "postgres+cdc://source/db"
	cfg.Stream = true
	cfg.IncrementalStrategy = config.StrategyMerge
	cfg.NoLoadTimestamp = true
	cfg.FlushInterval = time.Hour
	cfg.FlushRecords = 1
	p := &Pipeline{config: cfg, dest: &emptyInitialManagedDestination{}, cdcConnectorID: "connector"}

	err := p.runMultiTable(t.Context(), &staticMultiTableSource{})
	require.ErrorContains(t, err, "ReadAll must not run", "streaming CDC must reach ReadAll so a table appearing after the first GetTables call can be announced")
}

type lateTableSource struct {
	staticMultiTableSource
	table source.SourceTableInfo
}

func (s *lateTableSource) ReadAll(context.Context, source.MultiTableReadOptions) (<-chan source.RecordBatchResult, error) {
	records := make(chan source.RecordBatchResult, 1)
	records <- source.RecordBatchResult{TableName: s.table.Name, TableInfo: &s.table}
	close(records)
	return records, nil
}

type lateTableClaimCountingDestination struct {
	emptyInitialManagedDestination
	claimCalls int
}

func (d *lateTableClaimCountingDestination) ClaimCDCTarget(context.Context, string, destination.CDCTargetClaim) error {
	d.claimCalls++
	return nil
}

func TestRunMultiTableRejectsHardDeleteAppendForLateKeyedTable(t *testing.T) {
	for _, schemaOnlyKey := range []bool{false, true} {
		t.Run(fmt.Sprintf("schema_only_key=%t", schemaOnlyKey), func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.SourceURI = "postgres+cdc://source/db"
			cfg.Stream = true
			cfg.FullRefresh = true
			cfg.IncrementalStrategy = config.StrategyAppend
			cfg.CDCDeleteBehavior = config.CDCDeleteHard
			cfg.SchemaNaming = "snake_case"
			cfg.NoLoadTimestamp = true
			cfg.NoRunID = true
			cfg.Progress = config.ProgressLog
			cfg.FlushInterval = time.Hour
			cfg.FlushRecords = 1
			dest := &lateTableClaimCountingDestination{}
			p := &Pipeline{config: cfg, dest: dest, cdcConnectorID: "connector"}
			table := source.SourceTableInfo{
				Name: "public.late_events",
				Schema: &schema.TableSchema{
					Columns: []schema.Column{{Name: "eventId", DataType: schema.TypeInt64}},
				},
			}
			if schemaOnlyKey {
				table.Schema.PrimaryKeys = []string{"eventId"}
			} else {
				table.PrimaryKeys = []string{"eventId"}
			}

			err := p.runMultiTable(t.Context(), &lateTableSource{table: table})
			require.ErrorContains(t, err, "failed to normalize table public.late_events")
			require.ErrorContains(t, err, `cdc-delete-behavior "hard" requires the "merge" incremental strategy`)
			require.Zero(t, dest.claimCalls, "hard-delete strategy must be checked before claiming a newly discovered keyed table")
		})
	}
}

func TestMultiTableDestinationNamesChecksDestinationOverrideCollisions(t *testing.T) {
	tables := []source.SourceTableInfo{{Name: "public.orders"}, {Name: "sales.orders"}}

	_, err := multiTableDestinationNames(tables, 0, constantMultiTableNamer{}, config.TableNamingSchemaTable)
	require.ErrorContains(t, err, "multi-table destination collision")
	require.ErrorContains(t, err, "project.landing.shared")
}

func TestMultiTableDestinationNamesTableNaming(t *testing.T) {
	tables := []source.SourceTableInfo{
		{Name: "foo.A", DestSchema: "foo_cdc"},
		{Name: "foo.B", DestSchema: "foo_cdc"},
	}

	names, err := multiTableDestinationNames(tables, destination.MaxIdentifierLength("postgres"), nil, config.TableNamingTable)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"foo.A": "foo_cdc.A", "foo.B": "foo_cdc.B"}, names)
}

func TestMultiTableDestinationNamesTableNamingRejectsBasenameCollisions(t *testing.T) {
	tables := []source.SourceTableInfo{
		{Name: "foo.orders", DestSchema: "landing"},
		{Name: "bar.orders", DestSchema: "landing"},
	}

	_, err := multiTableDestinationNames(tables, destination.MaxIdentifierLength("postgres"), nil, config.TableNamingTable)
	require.ErrorContains(t, err, "multi-table destination collision")
	require.ErrorContains(t, err, "foo.orders")
	require.ErrorContains(t, err, "bar.orders")
	require.ErrorContains(t, err, "landing.orders")
}

func TestMultiTableDestinationNamesShortensLongFinalComponents(t *testing.T) {
	schemaPrefix := strings.Repeat("s", 40)
	tablePrefix := strings.Repeat("t", 40)
	tables := []source.SourceTableInfo{
		{Name: schemaPrefix + "." + tablePrefix + "_one", DestSchema: "landing"},
		{Name: schemaPrefix + "." + tablePrefix + "_two", DestSchema: "landing"},
	}

	first, err := multiTableDestinationNames(tables, destination.MaxIdentifierLength("postgres"), nil, config.TableNamingSchemaTable)
	require.NoError(t, err)
	second, err := multiTableDestinationNames(tables, destination.MaxIdentifierLength("postgres"), nil, config.TableNamingSchemaTable)
	require.NoError(t, err)
	require.Equal(t, first, second, "destination mapping changed across restart")
	require.NotEqual(t, first[tables[0].Name], first[tables[1].Name])
	for _, table := range tables {
		mapped := first[table.Name]
		require.True(t, strings.HasPrefix(mapped, "landing."))
		parts := tablename.Split(mapped)
		require.Len(t, parts, 2)
		require.LessOrEqual(t, len(parts[1]), destination.MaxIdentifierLength("postgres"))
	}
}

func TestMultiTableDestinationNamesShortensMultibyteFinalComponents(t *testing.T) {
	tables := []source.SourceTableInfo{
		{Name: strings.Repeat("é", 20) + "." + strings.Repeat("界", 14) + "一", DestSchema: "landing"},
		{Name: strings.Repeat("é", 20) + "." + strings.Repeat("界", 14) + "二", DestSchema: "landing"},
	}

	first, err := multiTableDestinationNames(tables, destination.MaxIdentifierLength("postgres"), nil, config.TableNamingSchemaTable)
	require.NoError(t, err)
	second, err := multiTableDestinationNames(tables, destination.MaxIdentifierLength("postgres"), nil, config.TableNamingSchemaTable)
	require.NoError(t, err)
	require.Equal(t, first, second, "multibyte destination mapping changed across restart")
	require.NotEqual(t, first[tables[0].Name], first[tables[1].Name])
	for _, table := range tables {
		mapped := first[table.Name]
		require.True(t, utf8.ValidString(mapped))
		parts := tablename.Split(mapped)
		require.Len(t, parts, 2)
		require.LessOrEqual(t, len(parts[1]), destination.MaxIdentifierLength("postgres"))
	}
}

func TestRunMultiTableRejectsPhysicalAliasClaimsBeforeEvolution(t *testing.T) {
	tables := []source.SourceTableInfo{
		{Name: "public.Orders", DestSchema: "landing", Schema: &schema.TableSchema{}},
		{Name: "public.orders", DestSchema: "landing", Schema: &schema.TableSchema{}},
	}
	dest := &caseFoldingManagedDestination{owners: make(map[string]string)}
	cfg := config.DefaultConfig()
	cfg.SourceURI = "postgres+cdc://source/db"
	cfg.NoLoadTimestamp = true
	cfg.Progress = config.ProgressLog
	p := &Pipeline{config: cfg, dest: dest, cdcConnectorID: "connector"}

	err := p.runMultiTable(t.Context(), &staticMultiTableSource{tables: tables})
	require.ErrorContains(t, err, "already claimed")
	require.Empty(t, p.schemaComparison, "physical alias reached schema evolution")
}

type missingTableCDCSource struct {
	connected bool
	closed    bool
	lease     *mockConnectorLease
}

func (s *missingTableCDCSource) Schemes() []string { return []string{"postgres+cdc"} }
func (s *missingTableCDCSource) Connect(context.Context, string) error {
	s.connected = true
	return nil
}

func (s *missingTableCDCSource) Close(context.Context) error {
	s.closed = true
	return nil
}

func (s *missingTableCDCSource) GetTable(context.Context, source.TableRequest) (source.SourceTable, error) {
	return nil, errors.New("GetTable must not run for a confirmed missing source table")
}
func (s *missingTableCDCSource) HandlesIncrementality() bool { return true }
func (s *missingTableCDCSource) ConnectorIdentity(context.Context) (source.ConnectorIdentity, error) {
	return source.ConnectorIdentity{Database: "source_db", Connector: "source-instance"}, nil
}

func (s *missingTableCDCSource) AcquireConnectorLease(context.Context, source.ConnectorLeaseOptions) (source.ConnectorLease, error) {
	return s.lease, nil
}

func (s *missingTableCDCSource) TableExists(context.Context, string) (bool, error) {
	return false, nil
}

type missingSourceManagedDestination struct {
	mockManagedCDCStateDestination
	connected     bool
	closed        bool
	prepareTables []string
	claimCalls    int
}

func (d *missingSourceManagedDestination) Connect(context.Context, string) error {
	d.connected = true
	return nil
}

func (d *missingSourceManagedDestination) Close(context.Context) error {
	d.closed = true
	return nil
}

func (d *missingSourceManagedDestination) PrepareTable(_ context.Context, opts destination.PrepareOptions) error {
	d.prepareTables = append(d.prepareTables, opts.Table)
	return nil
}

func (d *missingSourceManagedDestination) ClaimCDCTarget(context.Context, string, destination.CDCTargetClaim) error {
	d.claimCalls++
	return nil
}

func (d *missingSourceManagedDestination) Write(ctx context.Context, records <-chan source.RecordBatchResult, opts destination.WriteOptions) error {
	return d.WriteParallel(ctx, records, opts)
}

func (d *missingSourceManagedDestination) WriteParallel(_ context.Context, records <-chan source.RecordBatchResult, _ destination.WriteOptions) error {
	for result := range records {
		if result.Batch != nil {
			result.Batch.Release()
		}
		if result.Err != nil {
			return result.Err
		}
	}
	return nil
}

func TestRunMissingSourceTableDoesNotClaimDestination(t *testing.T) {
	oldSource, err := internalregistry.Default.GetSourceConstructor("postgres+cdc")
	require.NoError(t, err)
	defer internalregistry.Default.RegisterSource([]string{"postgres+cdc"}, oldSource)

	src := &missingTableCDCSource{lease: &mockConnectorLease{done: make(chan struct{})}}
	dest := &missingSourceManagedDestination{}
	internalregistry.Default.RegisterSource([]string{"postgres+cdc"}, func() interface{} { return src })
	internalregistry.Default.RegisterDestination([]string{"missing-source-managed"}, func() interface{} { return dest })

	cfg := config.DefaultConfig()
	cfg.SourceURI = "postgres+cdc://source/source_db?mode=batch"
	cfg.SourceTable = "public.typo_orders"
	cfg.DestURI = "missing-source-managed://destination/database"
	cfg.DestTable = "landing.orders"

	err = New(cfg).Run(t.Context())
	require.ErrorContains(t, err, `source table "public.typo_orders" does not exist`)
	require.True(t, src.connected)
	require.True(t, src.closed)
	require.True(t, dest.connected)
	require.True(t, dest.closed)
	require.Zero(t, dest.claimCalls, "missing source table poisoned the durable target registry")
	require.Len(t, dest.prepareTables, 1, "missing source table should only invalidate resumable state")
	require.Contains(t, dest.prepareTables[0], "cdc_state")
	for _, table := range dest.prepareTables {
		require.NotContains(t, table, "cdc_targets", "missing source table prepared the durable target registry")
	}
}

type mockLegacyBootstrapDestination struct {
	mockManagedCDCStateDestination
	maxLSN  string
	entries []destination.CDCStateEntry
}

func (m *mockLegacyBootstrapDestination) GetMaxCDCLSN(_ context.Context, _ string) (string, error) {
	return m.maxLSN, nil
}

func (m *mockLegacyBootstrapDestination) PrepareTable(_ context.Context, _ destination.PrepareOptions) error {
	return nil
}

func (m *mockLegacyBootstrapDestination) WriteCDCState(_ context.Context, records <-chan source.RecordBatchResult, _ destination.WriteOptions) error {
	for result := range records {
		if result.Err != nil {
			return result.Err
		}
		if result.Batch == nil {
			continue
		}
		batch := result.Batch
		for i := 0; i < int(batch.NumRows()); i++ {
			m.entries = append(m.entries, destination.CDCStateEntry{
				EventID:          batch.Column(0).(*array.String).Value(i),
				SourceTable:      batch.Column(3).(*array.String).Value(i),
				DestinationTable: batch.Column(4).(*array.String).Value(i),
				StateKind:        batch.Column(5).(*array.String).Value(i),
				Generation:       batch.Column(6).(*array.Int64).Value(i),
				Status:           batch.Column(7).(*array.String).Value(i),
				Position:         batch.Column(8).(*array.String).Value(i),
			})
		}
		batch.Release()
	}
	return nil
}

func (m *mockLegacyBootstrapDestination) LoadCDCState(_ context.Context, _, _ string) ([]destination.CDCStateEntry, error) {
	return append([]destination.CDCStateEntry(nil), m.entries...), nil
}

func (m *mockLegacyBootstrapDestination) DeleteCDCStateEvents(_ context.Context, _, _ string, _ []string) error {
	return nil
}

type mockValidatedManagedCDCStateDestination struct {
	mockManagedCDCStateDestination
	validationErr error
}

type mockMySQLCDCFencedDestination struct {
	mockManagedCDCStateDestination
}

func (m *mockMySQLCDCFencedDestination) SupportsCDCConditionalMerge() bool {
	return true
}

func (m *mockMySQLCDCFencedDestination) TruncateCDCTableIfIncarnation(context.Context, string, string) error {
	return nil
}

func (m *mockMySQLCDCFencedDestination) AcquireManagedCDCRunLease(context.Context, string) (source.ConnectorLease, error) {
	return &mockConnectorLease{done: make(chan struct{})}, nil
}

func (m *mockMySQLCDCFencedDestination) ClaimAndPrepareEmptyCDCTarget(context.Context, string, destination.CDCTargetClaim, destination.PrepareOptions) (string, error) {
	return "incarnation", nil
}

func (m *mockMySQLCDCFencedDestination) SupportsCDCConditionalSwap() bool {
	return true
}

func (m *mockMySQLCDCFencedDestination) CDCConditionalSwapIncarnations(context.Context, string, string) (string, string, error) {
	return "staging-incarnation", "result-incarnation", nil
}

func (m *mockValidatedManagedCDCStateDestination) ValidateManagedCDCState() error {
	return m.validationErr
}

type mockUnprunableCDCStateDestination struct {
	mockCDCResumeDestination
}

type mockUnfencedCDCStateDestination struct {
	mockCDCResumeDestination
}

type mockUnclaimableCDCStateDestination struct {
	mockCDCResumeDestination
}

func (m *mockUnprunableCDCStateDestination) TruncateTable(_ context.Context, _ string) error {
	return nil
}

func (m *mockUnprunableCDCStateDestination) LoadCDCState(_ context.Context, _, _ string) ([]destination.CDCStateEntry, error) {
	return nil, nil
}

func (m *mockUnfencedCDCStateDestination) TruncateTable(_ context.Context, _ string) error {
	return nil
}

func (m *mockUnfencedCDCStateDestination) LoadCDCState(_ context.Context, _, _ string) ([]destination.CDCStateEntry, error) {
	return nil, nil
}

func (m *mockUnfencedCDCStateDestination) DeleteCDCStateEvents(_ context.Context, _, _ string, _ []string) error {
	return nil
}

func (m *mockUnclaimableCDCStateDestination) TruncateTable(_ context.Context, _ string) error {
	return nil
}

func (m *mockUnclaimableCDCStateDestination) LoadCDCState(_ context.Context, _, _ string) ([]destination.CDCStateEntry, error) {
	return nil, nil
}

func (m *mockUnclaimableCDCStateDestination) LoadCDCStateFence(_ context.Context, _, _ string) (destination.CDCStateFence, error) {
	return destination.CDCStateFence{}, nil
}

func (m *mockUnclaimableCDCStateDestination) DeleteCDCStateEvents(_ context.Context, _, _ string, _ []string) error {
	return nil
}

func (m *mockManagedCDCStateDestination) TruncateTable(_ context.Context, _ string) error {
	return nil
}

func (m *mockManagedCDCStateDestination) LoadCDCState(_ context.Context, _, _ string) ([]destination.CDCStateEntry, error) {
	return nil, nil
}

func (m *mockManagedCDCStateDestination) LoadCDCStateFence(_ context.Context, _, _ string) (destination.CDCStateFence, error) {
	return destination.CDCStateFence{}, nil
}

func (m *mockLegacyBootstrapDestination) LoadCDCStateFence(_ context.Context, _, _ string) (destination.CDCStateFence, error) {
	var fence destination.CDCStateFence
	for _, entry := range m.entries {
		if entry.StateKind != "run" {
			continue
		}
		if entry.Generation > fence.Generation {
			fence.Generation = entry.Generation
			fence.RunEventIDs = fence.RunEventIDs[:0]
		}
		if entry.Generation == fence.Generation {
			fence.RunEventIDs = append(fence.RunEventIDs, entry.EventID)
		}
	}
	return fence, nil
}

func (m *mockManagedCDCStateDestination) DeleteCDCStateEvents(_ context.Context, _, _ string, _ []string) error {
	return nil
}

type mockSchemaEvolutionDestination struct {
	mockDestination
}

type normalizingMockSchemaEvolutionDestination struct {
	*mockSchemaEvolutionDestination
}

func (m *normalizingMockSchemaEvolutionDestination) NormalizeSchemaEvolutionColumn(col schema.Column) schema.Column {
	if col.DataType == schema.TypeBoolean {
		col.DataType = schema.TypeInt64
	}
	return col
}

func (m *normalizingMockSchemaEvolutionDestination) NormalizeSchemaEvolutionSourceColumn(source, dest schema.Column) schema.Column {
	return (&mssql.MSSQLDestination{}).NormalizeSchemaEvolutionSourceColumn(source, dest)
}

func (m *mockSchemaEvolutionDestination) ApplySchemaEvolution(_ context.Context, _ string, _ *schemaevolution.SchemaComparison) ([]string, error) {
	return nil, nil
}

func (m *mockSchemaEvolutionDestination) SupportsColumnTypeChanges() bool {
	return true
}

func TestRunRejectsChangeTrackingSQLLimitBeforeSourceLookup(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.SourceURI = "mssql+ct://example:1433/app"
	cfg.SourceTable = "dbo.items"
	cfg.DestURI = "unsupported-destination://out"
	cfg.SQLLimit = 10

	err := New(cfg).Run(context.Background())
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if !strings.Contains(err.Error(), "sql-limit") {
		t.Fatalf("expected sql-limit validation error, got %v", err)
	}
	if strings.Contains(err.Error(), "failed to get source") || strings.Contains(err.Error(), "failed to get destination") {
		t.Fatalf("expected validation before source/destination lookup, got %v", err)
	}
}

func TestValidateChangeTrackingDestinationAcceptsResumeProvider(t *testing.T) {
	err := validateChangeTrackingDestination(&mockCDCResumeDestination{
		mockDestination: mockDestination{scheme: "mock"},
	})
	if err != nil {
		t.Fatalf("expected resume provider to pass validation, got %v", err)
	}
}

func TestRejectUnprovenLegacyCDCTarget(t *testing.T) {
	ctx := context.Background()
	dest := &mockLegacyBootstrapDestination{
		mockManagedCDCStateDestination: mockManagedCDCStateDestination{
			mockCDCResumeDestination: mockCDCResumeDestination{mockDestination: mockDestination{
				tableSchema: &schema.TableSchema{},
			}},
		},
		maxLSN: "00000000/0000002A",
	}
	err := rejectUnprovenLegacyCDCTarget(ctx, dest, "public.orders", "raw.orders")
	if err == nil || !strings.Contains(err.Error(), "--full-refresh") {
		t.Fatalf("expected fail-closed full-refresh error, got %v", err)
	}
	if len(dest.entries) != 0 {
		t.Fatalf("raw target LSN was certified into managed state: %+v", dest.entries)
	}

	dest.maxLSN = ""
	if err := rejectUnprovenLegacyCDCTarget(ctx, dest, "public.orders", "raw.orders"); err != nil {
		t.Fatalf("empty target must allow a snapshot: %v", err)
	}
}

func TestManagedCDCStateDestinationRequiresReaderFencePrunerAndTruncate(t *testing.T) {
	if supportsDestinationManagedCDCState(&mockDestination{}) {
		t.Fatal("destination without CDC capabilities must not use managed CDC state")
	}
	if supportsDestinationManagedCDCState(&mockCDCResumeDestination{}) {
		t.Fatal("legacy resume-only destination must not use managed CDC state")
	}
	if supportsDestinationManagedCDCState(&mockUnprunableCDCStateDestination{}) {
		t.Fatal("destination without connector-scoped pruning must not use managed CDC state")
	}
	if supportsDestinationManagedCDCState(&mockUnfencedCDCStateDestination{}) {
		t.Fatal("destination without compact ownership fencing must not use managed CDC state")
	}
	if !supportsDestinationManagedCDCState(&mockManagedCDCStateDestination{}) {
		t.Fatal("destination with state-read, state-prune, and truncate capabilities must use managed CDC state")
	}
}

func TestValidateDestinationManagedCDCState(t *testing.T) {
	unsupported := &mockDestination{scheme: "unsupported"}
	if err := validateDestinationManagedCDCState(unsupported); err == nil || !strings.Contains(err.Error(), "destination-managed state") {
		t.Fatalf("destination without managed state validation error = %v", err)
	}
	legacyOnly := &mockCDCResumeDestination{mockDestination: mockDestination{scheme: "legacy-only"}}
	if err := validateDestinationManagedCDCState(legacyOnly); err == nil || !strings.Contains(err.Error(), "cannot safely run managed CDC") {
		t.Fatalf("legacy resume-only destination validation error = %v", err)
	}
	unclaimable := &mockUnclaimableCDCStateDestination{}
	if !supportsDestinationManagedCDCState(unclaimable) {
		t.Fatal("state-capable destination should reach managed CDC validation")
	}
	if err := validateDestinationManagedCDCState(unclaimable); err == nil || !strings.Contains(err.Error(), "atomic destination-table claims") {
		t.Fatalf("unclaimable destination validation error = %v", err)
	}
	if err := validateDestinationManagedCDCState(&mockManagedCDCStateDestination{}); err != nil {
		t.Fatalf("destination without validator was rejected: %v", err)
	}
	if err := validateDestinationManagedCDCState(snowflakedest.NewSnowflakeDestination()); err != nil {
		t.Fatalf("Snowflake destination must pass managed CDC validation: %v", err)
	}
	if err := validateDestinationManagedCDCState(&mockUnsafeToastCDCStateDestination{}); err == nil || !strings.Contains(err.Error(), "unchanged TOAST") {
		t.Fatalf("destination without unchanged-TOAST merge support validation error = %v", err)
	}
	if err := validateDestinationManagedCDCState(&mockValidatedManagedCDCStateDestination{}); err != nil {
		t.Fatalf("valid managed CDC destination was rejected: %v", err)
	}
	err := validateDestinationManagedCDCState(&mockValidatedManagedCDCStateDestination{validationErr: errors.New("consistency ONE is unsafe")})
	if err == nil || !strings.Contains(err.Error(), "consistency ONE is unsafe") {
		t.Fatalf("validation error = %v, want consistency rejection", err)
	}
}

func TestValidateMySQLCDCMutationFencing(t *testing.T) {
	unsupported := &mockManagedCDCStateDestination{}
	require.ErrorContains(t, validateMySQLCDCMutationFencing(unsupported, false), "atomic target-incarnation fencing for merge")
	require.NoError(t, validateMySQLCDCMutationFencing(&mockMySQLCDCFencedDestination{}, false))
	require.NoError(t, validateMySQLCDCMutationFencing(postgresdest.NewPostgresDestination(), true),
		"the PostgreSQL destination must satisfy every MySQL CDC fencing capability, including atomic multi-table merge")
}

type mockCDCHardDeleteDestination struct {
	mockDestination
	supported bool
}

func (d *mockCDCHardDeleteDestination) SupportsCDCHardDelete() bool { return d.supported }

func TestValidateCDCDeleteBehavior(t *testing.T) {
	hard := &config.IngestConfig{CDCDeleteBehavior: config.CDCDeleteHard}
	soft := &config.IngestConfig{CDCDeleteBehavior: config.CDCDeleteSoft}
	capable := &mockCDCHardDeleteDestination{mockDestination: mockDestination{scheme: "mock"}, supported: true}

	require.NoError(t, validateCDCDeleteBehavior(soft, &mockDestination{scheme: "mock"}, false))
	require.NoError(t, validateCDCDeleteBehavior(hard, capable, true))
	require.ErrorContains(t, validateCDCDeleteBehavior(hard, &mockDestination{scheme: "mock"}, true), `not supported by destination scheme "mock"`)
	require.ErrorContains(t, validateCDCDeleteBehavior(hard, &mockCDCHardDeleteDestination{mockDestination: mockDestination{scheme: "mock"}}, true), "not supported")
	require.ErrorContains(t, validateCDCDeleteBehavior(hard, capable, false), "requires destination-managed CDC state")
}

func TestValidateCDCDeleteStrategyAfterResolution(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		strategy              config.IncrementalStrategy
		explicit              bool
		primaryKeys           []string
		fullRefresh           bool
		stream                bool
		softDeletes           bool
		handlesIncrementality bool
		tableStrategy         config.IncrementalStrategy
		wantStrategy          config.IncrementalStrategy
		wantErr               bool
	}{
		{name: "programmatic append with keys", strategy: config.StrategyAppend, primaryKeys: []string{"id"}, wantStrategy: config.StrategyAppend, wantErr: true},
		{name: "explicit append with keys", strategy: config.StrategyAppend, explicit: true, primaryKeys: []string{"id"}, wantStrategy: config.StrategyAppend, wantErr: true},
		{name: "default replace resolves to merge", strategy: config.StrategyReplace, primaryKeys: []string{"id"}, wantStrategy: config.StrategyMerge},
		{name: "empty strategy resolves to merge", primaryKeys: []string{"id"}, wantStrategy: config.StrategyMerge},
		{name: "keyless default resolves to append", strategy: config.StrategyReplace, wantStrategy: config.StrategyAppend},
		{name: "keyless streaming refresh resolves to append", fullRefresh: true, stream: true, wantStrategy: config.StrategyAppend},
		{name: "streaming refresh resolves to merge", primaryKeys: []string{"id"}, fullRefresh: true, stream: true, wantStrategy: config.StrategyMerge},
		{name: "batch refresh resolves to replace", primaryKeys: []string{"id"}, fullRefresh: true, wantStrategy: config.StrategyReplace},
		{name: "explicit merge batch refresh resolves to replace", strategy: config.StrategyMerge, explicit: true, primaryKeys: []string{"id"}, fullRefresh: true, wantStrategy: config.StrategyReplace},
		{name: "keyless batch refresh resolves to replace", fullRefresh: true, wantStrategy: config.StrategyReplace},
		{name: "streaming refresh rejects keyed append", strategy: config.StrategyAppend, primaryKeys: []string{"id"}, fullRefresh: true, stream: true, wantStrategy: config.StrategyAppend, wantErr: true},
		{name: "soft deletes allow append with keys", strategy: config.StrategyAppend, primaryKeys: []string{"id"}, softDeletes: true, wantStrategy: config.StrategyAppend},
		{name: "source resolves to append with keys", strategy: config.StrategyMerge, primaryKeys: []string{"id"}, handlesIncrementality: true, tableStrategy: config.StrategyAppend, wantStrategy: config.StrategyAppend, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.IngestConfig{
				SourceURI:                   "postgres+cdc://localhost/db",
				CDCDeleteBehavior:           config.CDCDeleteHard,
				IncrementalStrategy:         tc.strategy,
				IncrementalStrategyExplicit: tc.explicit,
				FullRefresh:                 tc.fullRefresh,
				Stream:                      tc.stream,
			}
			if tc.softDeletes {
				cfg.CDCDeleteBehavior = config.CDCDeleteSoft
			}
			table := &mockSourceTable{pks: tc.primaryKeys, strategy: tc.tableStrategy}
			src := &incrementalitySource{handlesIncrementality: tc.handlesIncrementality}
			resolvedStrategy := resolveStrategy(cfg, src, table)
			require.Equal(t, tc.wantStrategy, resolvedStrategy)
			err := validateCDCDeleteStrategy(cfg, resolvedStrategy, resolvePrimaryKeys(cfg, table))
			if tc.wantErr {
				require.ErrorContains(t, err, `cdc-delete-behavior "hard" requires the "merge" incremental strategy`)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateChangeTrackingDestinationAcceptsIceberg(t *testing.T) {
	require.NoError(t, validateChangeTrackingDestination(icebergdest.NewDestination()))
}

func TestValidateChangeTrackingDestinationRequiresResumeProvider(t *testing.T) {
	err := validateChangeTrackingDestination(&mockDestination{scheme: "mock"})

	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if !strings.Contains(err.Error(), "resume cursors") {
		t.Fatalf("expected resume cursor error, got %v", err)
	}
}

func TestValidateIncrementalPredicate(t *testing.T) {
	cfg := &config.IngestConfig{IncrementalPredicate: "t.event_date >= DATE '2026-01-01'"}
	supported := &mockPredicateDestination{mockDestination: mockDestination{scheme: "bigquery"}}

	if err := validateIncrementalPredicate(cfg, supported, config.StrategyMerge); err != nil {
		t.Fatalf("expected merge predicate to be accepted, got %v", err)
	}
	if err := validateIncrementalPredicate(cfg, supported, config.StrategyAppend); err == nil {
		t.Fatal("expected non-merge strategy to be rejected")
	}
	if err := validateIncrementalPredicate(cfg, &mockDestination{scheme: "mock"}, config.StrategyMerge); err == nil {
		t.Fatal("expected unsupported destination to be rejected")
	}
	if err := validateIncrementalPredicate(cfg, supported, config.StrategyDeleteInsert); err == nil {
		t.Fatal("expected delete+insert to be rejected by a merge-only predicate destination")
	}

	deleteInsert := &mockDeleteInsertPredicateDestination{mockDestination: mockDestination{scheme: "postgres"}}
	if err := validateIncrementalPredicate(cfg, deleteInsert, config.StrategyDeleteInsert); err != nil {
		t.Fatalf("expected delete+insert predicate to be accepted, got %v", err)
	}
	if err := validateIncrementalPredicate(cfg, deleteInsert, config.StrategyMerge); err == nil {
		t.Fatal("expected merge to be rejected by a delete+insert-only predicate destination")
	}
	if err := validateIncrementalPredicate(cfg, deleteInsert, config.StrategySCD2); err == nil {
		t.Fatal("expected scd2 to be rejected")
	}
}

func TestValidateExtractPartitionSupportAllowsDifferentIncrementalKey(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ExtractPartitionBy = "created_at"
	cfg.IncrementalKey = "updated_at"

	table := &source.DynamicSourceTable{
		TableName:                        "orders",
		TableSupportsExtractPartitioning: true,
	}

	if err := validateExtractPartitionSupport(cfg, table); err != nil {
		t.Fatalf("expected different keys to pass validation, got %v", err)
	}
}

func TestValidateExtractPartitionSupportAllowsMatchingIncrementalKey(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ExtractPartitionBy = "created_at"
	cfg.IncrementalKey = "CREATED_AT"

	table := &source.DynamicSourceTable{
		TableName:                        "orders",
		TableSupportsExtractPartitioning: true,
	}

	if err := validateExtractPartitionSupport(cfg, table); err != nil {
		t.Fatalf("expected matching keys to pass validation, got %v", err)
	}
}

func TestValidateExtractPartitionSupportUsesCustomQueryCapability(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ExtractPartitionBy = "created_at"

	supported := &source.DynamicSourceTable{
		TableName:                        source.CustomQueryTableName,
		TableSupportsExtractPartitioning: true,
	}
	if err := validateExtractPartitionSupport(cfg, supported); err != nil {
		t.Fatalf("expected partition-aware custom query to pass validation, got %v", err)
	}

	unsupported := &source.DynamicSourceTable{TableName: source.CustomQueryTableName}
	if err := validateExtractPartitionSupport(cfg, unsupported); err == nil {
		t.Fatal("expected custom query without partition capability to be rejected")
	}
}

func TestValidateExtractPartitionStrategyAllowsReplace(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ExtractPartitionBy = "created_at"
	cfg.IncrementalStrategy = config.StrategyReplace

	if err := validateExtractPartitionStrategy(cfg, config.StrategyReplace, &mockDestination{}); err != nil {
		t.Fatalf("expected replace to support extract partitioning, got %v", err)
	}
}

func TestValidateExtractPartitionStrategyAllowsAtomicPostgresReplace(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ExtractPartitionBy = "created_at"
	cfg.IncrementalStrategy = config.StrategyReplace
	cfg.DestURI = "postgres://localhost/db"

	if err := validateExtractPartitionStrategy(cfg, config.StrategyReplace, &atomicTruncateInsertMockDestination{}); err != nil {
		t.Fatalf("expected atomic PostgreSQL replace to support extract partitioning, got %v", err)
	}
}

func TestValidateExtractPartitionStrategyRejectsNonAtomicPostgresReplace(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ExtractPartitionBy = "created_at"
	cfg.IncrementalStrategy = config.StrategyReplace
	cfg.DestURI = "postgres://localhost/db"

	err := validateExtractPartitionStrategy(cfg, config.StrategyReplace, &mockDestination{})
	if err == nil || !strings.Contains(err.Error(), "cannot stage the complete extract") {
		t.Fatalf("expected non-atomic PostgreSQL replace validation error, got %v", err)
	}
}

func TestApplyExtractReadSchemaOverridesKeepsMetadataColumnName(t *testing.T) {
	tableSchema := &schema.TableSchema{
		Columns: []schema.Column{{Name: "PARTITION_ID", DataType: schema.TypeString}},
	}

	err := applyExtractReadSchemaOverrides(tableSchema, "partition_id:bigint", "snake_case")
	if err != nil {
		t.Fatalf("applyExtractReadSchemaOverrides() error = %v", err)
	}
	if got := tableSchema.Columns[0].Name; got != "PARTITION_ID" {
		t.Fatalf("column name = %q, want PARTITION_ID", got)
	}
	if got := tableSchema.Columns[0].DataType; got != schema.TypeInt64 {
		t.Fatalf("column type = %s, want %s", got, schema.TypeInt64)
	}
}

func TestValidateChangeTrackingDestinationRunsForFullRefreshRequirement(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.SourceURI = "mssql+ct://example:1433/app"
	cfg.SourceTable = "dbo.items"
	cfg.DestURI = "mock://dest"
	cfg.FullRefresh = true

	requireChangeTrackingValidation := isChangeTrackingSource(cfg.SourceURI)
	if !requireChangeTrackingValidation {
		t.Fatal("expected mssql+ct URI to require destination validation")
	}
	err := validateChangeTrackingDestination(&mockCDCResumeDestination{
		mockDestination: mockDestination{scheme: "mock"},
	})
	if err != nil {
		t.Fatalf("expected full-refresh validation to accept resume provider, got %v", err)
	}
}

func TestSetupNamingConvention(t *testing.T) {
	camelCaseSource := schema.TableSchema{
		Columns: []schema.Column{
			{Name: "date", DataType: schema.TypeDate},
			{Name: "currencyCode", DataType: schema.TypeString},
			{Name: "baseCurrency", DataType: schema.TypeString},
			{Name: "rate", DataType: schema.TypeFloat64},
		},
		PrimaryKeys:    []string{"date", "currencyCode", "baseCurrency"},
		IncrementalKey: "currencyCode",
	}

	ingestrDestSchema := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "date", DataType: schema.TypeDate},
			{Name: "currency_code", DataType: schema.TypeString},
			{Name: "base_currency", DataType: schema.TypeString},
			{Name: "rate", DataType: schema.TypeFloat64},
			{Name: "_dlt_load_id", DataType: schema.TypeString},
			{Name: "_dlt_id", DataType: schema.TypeString},
		},
	}

	tests := []struct {
		name               string
		schemaNaming       string
		destSchema         *schema.TableSchema
		wantColumns        []string
		wantPrimaryKeys    []string
		wantIncrementalKey string
		wantRenamer        bool
	}{
		// SchemaNaming="" defaults to snake_case
		{
			name:               "default naming converts to snake_case",
			schemaNaming:       "",
			destSchema:         ingestrDestSchema,
			wantColumns:        []string{"date", "currency_code", "base_currency", "rate"},
			wantPrimaryKeys:    []string{"date", "currency_code", "base_currency"},
			wantIncrementalKey: "currency_code",
			wantRenamer:        true,
		},
		// SchemaNaming="auto" with ingestr dest → detects snake_case
		{
			name:               "auto with ingestr dest detects snake_case",
			schemaNaming:       "auto",
			destSchema:         ingestrDestSchema,
			wantColumns:        []string{"date", "currency_code", "base_currency", "rate"},
			wantPrimaryKeys:    []string{"date", "currency_code", "base_currency"},
			wantIncrementalKey: "currency_code",
			wantRenamer:        true,
		},
		// Dest table doesn't exist yet → default still uses snake_case
		{
			name:               "default naming with no dest table uses snake_case",
			schemaNaming:       "",
			destSchema:         nil,
			wantColumns:        []string{"date", "currency_code", "base_currency", "rate"},
			wantPrimaryKeys:    []string{"date", "currency_code", "base_currency"},
			wantIncrementalKey: "currency_code",
			wantRenamer:        true,
		},
		// Explicit "direct" with ingestr dest → respects user choice, no renaming
		{
			name:               "explicit direct with ingestr dest stays direct",
			schemaNaming:       "direct",
			destSchema:         ingestrDestSchema,
			wantColumns:        []string{"date", "currencyCode", "baseCurrency", "rate"},
			wantPrimaryKeys:    []string{"date", "currencyCode", "baseCurrency"},
			wantIncrementalKey: "currencyCode",
			wantRenamer:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Copy source schema so each test starts fresh
			src := camelCaseSource
			src.Columns = make([]schema.Column, len(camelCaseSource.Columns))
			copy(src.Columns, camelCaseSource.Columns)
			src.PrimaryKeys = make([]string, len(camelCaseSource.PrimaryKeys))
			copy(src.PrimaryKeys, camelCaseSource.PrimaryKeys)

			p := &Pipeline{
				config: &config.IngestConfig{
					DestTable:    "exchange_rates",
					SchemaNaming: tt.schemaNaming,
				},
				dest: &mockDestination{tableSchema: tt.destSchema},
			}

			err := p.setupNamingConvention(context.Background(), &src)
			if err != nil {
				t.Fatalf("setupNamingConvention() error = %v", err)
			}

			gotColumns := src.ColumnNames()
			if len(gotColumns) != len(tt.wantColumns) {
				t.Fatalf("columns length = %d, want %d", len(gotColumns), len(tt.wantColumns))
			}
			for i, want := range tt.wantColumns {
				if gotColumns[i] != want {
					t.Errorf("column[%d] = %q, want %q", i, gotColumns[i], want)
				}
			}

			if len(src.PrimaryKeys) != len(tt.wantPrimaryKeys) {
				t.Fatalf("primary keys length = %d, want %d", len(src.PrimaryKeys), len(tt.wantPrimaryKeys))
			}
			for i, want := range tt.wantPrimaryKeys {
				if src.PrimaryKeys[i] != want {
					t.Errorf("primary key[%d] = %q, want %q", i, src.PrimaryKeys[i], want)
				}
			}

			if src.IncrementalKey != tt.wantIncrementalKey {
				t.Errorf("incremental key = %q, want %q", src.IncrementalKey, tt.wantIncrementalKey)
			}

			hasRenamer := p.columnRenamer != nil && p.columnRenamer.HasRenames()
			if hasRenamer != tt.wantRenamer {
				t.Errorf("has renamer = %v, want %v", hasRenamer, tt.wantRenamer)
			}
		})
	}

	// Test with mostly single-word columns (team_members scenario):
	// only 1 camelCase column vs 3 single-word columns, ingestr dest must still convert
	t.Run("ingestr dest with mostly single-word columns still converts to snake_case", func(t *testing.T) {
		src := schema.TableSchema{
			Columns: []schema.Column{
				{Name: "isRemoved", DataType: schema.TypeBoolean},
				{Name: "name", DataType: schema.TypeString},
				{Name: "role", DataType: schema.TypeString},
				{Name: "email", DataType: schema.TypeString},
			},
		}
		destSchema := &schema.TableSchema{
			Columns: []schema.Column{
				{Name: "is_removed", DataType: schema.TypeBoolean},
				{Name: "name", DataType: schema.TypeString},
				{Name: "role", DataType: schema.TypeString},
				{Name: "email", DataType: schema.TypeString},
				{Name: "_dlt_load_id", DataType: schema.TypeString},
				{Name: "_dlt_id", DataType: schema.TypeString},
			},
		}

		p := &Pipeline{
			config: &config.IngestConfig{
				DestTable: "team_members",
			},
			dest: &mockDestination{tableSchema: destSchema},
		}

		err := p.setupNamingConvention(context.Background(), &src)
		if err != nil {
			t.Fatalf("setupNamingConvention() error = %v", err)
		}

		wantColumns := []string{"is_removed", "name", "role", "email"}
		gotColumns := src.ColumnNames()
		if len(gotColumns) != len(wantColumns) {
			t.Fatalf("columns length = %d, want %d", len(gotColumns), len(wantColumns))
		}
		for i, want := range wantColumns {
			if gotColumns[i] != want {
				t.Errorf("column[%d] = %q, want %q", i, gotColumns[i], want)
			}
		}

		hasRenamer := p.columnRenamer != nil && p.columnRenamer.HasRenames()
		if !hasRenamer {
			t.Error("expected column renamer to be set")
		}
	})
}

func TestApplyColumnOverrides(t *testing.T) {
	tests := []struct {
		name      string
		columns   string
		schema    schema.TableSchema
		wantTypes map[string]schema.DataType
		wantErr   bool
	}{
		{
			name:    "no overrides",
			columns: "",
			schema: schema.TableSchema{
				Columns: []schema.Column{
					{Name: "id", DataType: schema.TypeString},
				},
			},
			wantTypes: map[string]schema.DataType{"id": schema.TypeString},
		},
		{
			name:    "override inferred string to timestamptz",
			columns: "LastViewedDate:timestamptz",
			schema: schema.TableSchema{
				Columns: []schema.Column{
					{Name: "Id", DataType: schema.TypeString},
					{Name: "LastViewedDate", DataType: schema.TypeString},
					{Name: "Name", DataType: schema.TypeString},
				},
			},
			wantTypes: map[string]schema.DataType{
				"Id":             schema.TypeString,
				"LastViewedDate": schema.TypeTimestampTZ,
				"Name":           schema.TypeString,
			},
		},
		{
			name:    "multiple overrides",
			columns: "score:float64,count:bigint,created_at:timestamp",
			schema: schema.TableSchema{
				Columns: []schema.Column{
					{Name: "score", DataType: schema.TypeString},
					{Name: "count", DataType: schema.TypeString},
					{Name: "created_at", DataType: schema.TypeString},
					{Name: "name", DataType: schema.TypeString},
				},
			},
			wantTypes: map[string]schema.DataType{
				"score":      schema.TypeFloat64,
				"count":      schema.TypeInt64,
				"created_at": schema.TypeTimestampTZ,
				"name":       schema.TypeString,
			},
		},
		{
			name:    "override column not in schema is ignored",
			columns: "nonexistent:bigint",
			schema: schema.TableSchema{
				Columns: []schema.Column{
					{Name: "id", DataType: schema.TypeString},
				},
			},
			wantTypes: map[string]schema.DataType{"id": schema.TypeString},
		},
		{
			name:    "invalid override format returns error",
			columns: "badformat",
			schema: schema.TableSchema{
				Columns: []schema.Column{
					{Name: "id", DataType: schema.TypeString},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := tt.schema
			src.Columns = make([]schema.Column, len(tt.schema.Columns))
			copy(src.Columns, tt.schema.Columns)

			p := &Pipeline{
				config: &config.IngestConfig{
					Columns: tt.columns,
				},
			}

			err := p.applyColumnOverrides(&src)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("applyColumnOverrides() error = %v", err)
			}

			for _, col := range src.Columns {
				wantType, ok := tt.wantTypes[col.Name]
				if !ok {
					t.Errorf("unexpected column %q", col.Name)
					continue
				}
				if col.DataType != wantType {
					t.Errorf("column %q: type = %v, want %v", col.Name, col.DataType, wantType)
				}
			}
		})
	}
}

// mutableMockDestination simulates a destination whose table schema changes between runs.
type mutableMockDestination struct {
	mockDestination
	schemas []*schema.TableSchema
	callIdx int
}

func (m *mutableMockDestination) GetTableSchema(_ context.Context, _ string) (*schema.TableSchema, error) {
	if m.callIdx >= len(m.schemas) {
		return m.schemas[len(m.schemas)-1], nil
	}
	s := m.schemas[m.callIdx]
	m.callIdx++
	return s, nil
}

func simulateRun(t *testing.T, p *Pipeline, sourceSchema *schema.TableSchema) []string {
	t.Helper()
	src := *sourceSchema
	src.Columns = make([]schema.Column, len(sourceSchema.Columns))
	copy(src.Columns, sourceSchema.Columns)
	src.PrimaryKeys = make([]string, len(sourceSchema.PrimaryKeys))
	copy(src.PrimaryKeys, sourceSchema.PrimaryKeys)

	p.columnRenamer = nil

	err := p.setupNamingConvention(context.Background(), &src)
	if err != nil {
		t.Fatalf("setupNamingConvention() error = %v", err)
	}
	return src.ColumnNames()
}

func assertColumns(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("[%s] column count = %d, want %d\n  got:  %v\n  want: %v", label, len(got), len(want), got, want)
		return
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%s] column[%d] = %q, want %q\n  got:  %v\n  want: %v", label, i, got[i], want[i], got, want)
			return
		}
	}
}

func runLabel(i int) string {
	return fmt.Sprintf("run%d", i)
}

func TestApplyExcludedColumnsNamingAware(t *testing.T) {
	source := schema.TableSchema{
		Columns: []schema.Column{
			{Name: "UserId", DataType: schema.TypeInt64, IsPrimaryKey: true},
			{Name: "FullName", DataType: schema.TypeString},
			{Name: "SecretToken", DataType: schema.TypeString},
		},
		PrimaryKeys:    []string{"UserId"},
		IncrementalKey: "FullName",
	}

	tests := []struct {
		name         string
		schemaNaming string
		exclude      []string
		wantColumns  []string
		wantPKs      []string
		wantIncKey   string
	}{
		{
			name:         "exclude by source name",
			schemaNaming: "snake_case",
			exclude:      []string{"SecretToken"},
			wantColumns:  []string{"UserId", "FullName"},
			wantPKs:      []string{"UserId"},
			wantIncKey:   "FullName",
		},
		{
			name:         "exclude by destination snake_case name",
			schemaNaming: "snake_case",
			exclude:      []string{"secret_token"},
			wantColumns:  []string{"UserId", "FullName"},
			wantPKs:      []string{"UserId"},
			wantIncKey:   "FullName",
		},
		{
			name:         "exclude incremental key by destination name",
			schemaNaming: "snake_case",
			exclude:      []string{"full_name"},
			wantColumns:  []string{"UserId", "SecretToken"},
			wantPKs:      []string{"UserId"},
			wantIncKey:   "",
		},
		{
			name:         "exclude primary key by destination name",
			schemaNaming: "snake_case",
			exclude:      []string{"user_id"},
			wantColumns:  []string{"FullName", "SecretToken"},
			wantPKs:      []string{},
			wantIncKey:   "FullName",
		},
		{
			name:         "exclude primary key by source name",
			schemaNaming: "snake_case",
			exclude:      []string{"UserId"},
			wantColumns:  []string{"FullName", "SecretToken"},
			wantPKs:      []string{},
			wantIncKey:   "FullName",
		},
		{
			name:         "direct naming does not match snake_case name",
			schemaNaming: "direct",
			exclude:      []string{"secret_token", "user_id"},
			wantColumns:  []string{"UserId", "FullName", "SecretToken"},
			wantPKs:      []string{"UserId"},
			wantIncKey:   "FullName",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := source
			src.Columns = make([]schema.Column, len(source.Columns))
			copy(src.Columns, source.Columns)
			src.PrimaryKeys = append([]string(nil), source.PrimaryKeys...)

			p := &Pipeline{
				config: &config.IngestConfig{
					DestTable:         "users_out",
					SchemaNaming:      tt.schemaNaming,
					SQLExcludeColumns: tt.exclude,
				},
				dest: &mockDestination{},
			}

			namingConv, err := p.resolveNamingConvention(context.Background(), &src)
			if err != nil {
				t.Fatalf("resolveNamingConvention() error = %v", err)
			}

			got := p.applyExcludedColumnsToSchema(&src, namingConv)
			gotColumns := got.ColumnNames()
			if len(gotColumns) != len(tt.wantColumns) {
				t.Fatalf("columns = %v, want %v", gotColumns, tt.wantColumns)
			}
			for i, want := range tt.wantColumns {
				if gotColumns[i] != want {
					t.Errorf("column[%d] = %q, want %q", i, gotColumns[i], want)
				}
			}
			if len(got.PrimaryKeys) != len(tt.wantPKs) {
				t.Fatalf("primary keys = %v, want %v", got.PrimaryKeys, tt.wantPKs)
			}
			for i, want := range tt.wantPKs {
				if got.PrimaryKeys[i] != want {
					t.Errorf("primary key[%d] = %q, want %q", i, got.PrimaryKeys[i], want)
				}
			}
			if got.IncrementalKey != tt.wantIncKey {
				t.Errorf("incremental key = %q, want %q", got.IncrementalKey, tt.wantIncKey)
			}
		})
	}
}

func TestApplyDestinationSchemaConstraints_OracleStringIncrementalKey(t *testing.T) {
	tableSchema := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeInt64},
			{Name: "cursor", DataType: schema.TypeString},
			{Name: "payload", DataType: schema.TypeString},
		},
		IncrementalKey: "cursor",
	}
	p := &Pipeline{dest: &mockDestination{scheme: "oracle"}}

	p.applyDestinationSchemaConstraints(tableSchema)

	if tableSchema.Columns[1].MaxLength != oracleComparableStringLen {
		t.Fatalf("incremental key MaxLength = %d, want %d", tableSchema.Columns[1].MaxLength, oracleComparableStringLen)
	}
	if tableSchema.Columns[2].MaxLength != 0 {
		t.Fatalf("non-incremental string MaxLength = %d, want 0", tableSchema.Columns[2].MaxLength)
	}
}

func TestApplyDestinationSchemaConstraints_HanaStringIncrementalKey(t *testing.T) {
	tableSchema := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeInt64},
			{Name: "cursor", DataType: schema.TypeString},
			{Name: "payload", DataType: schema.TypeString},
		},
		IncrementalKey: "cursor",
	}
	p := &Pipeline{dest: &mockDestination{scheme: "hana"}}

	p.applyDestinationSchemaConstraints(tableSchema)

	if tableSchema.Columns[1].MaxLength != hanaComparableStringLen {
		t.Fatalf("incremental key MaxLength = %d, want %d", tableSchema.Columns[1].MaxLength, hanaComparableStringLen)
	}
	if tableSchema.Columns[2].MaxLength != 0 {
		t.Fatalf("non-incremental string MaxLength = %d, want 0", tableSchema.Columns[2].MaxLength)
	}
}

func TestApplyDestinationSchemaConstraints_HanaBinaryIncrementalKey(t *testing.T) {
	tableSchema := &schema.TableSchema{
		Columns:        []schema.Column{{Name: "cursor", DataType: schema.TypeBinary}},
		IncrementalKey: "cursor",
	}
	p := &Pipeline{dest: &mockDestination{scheme: "hana"}}

	p.applyDestinationSchemaConstraints(tableSchema)

	if tableSchema.Columns[0].MaxLength != hanaComparableStringLen {
		t.Fatalf("incremental key MaxLength = %d, want %d", tableSchema.Columns[0].MaxLength, hanaComparableStringLen)
	}
}

func TestValidateExistingDestinationSchemaConstraints_HanaDeleteInsertLOBKey(t *testing.T) {
	p := &Pipeline{dest: &mockDestination{scheme: "hana"}}
	tableSchema := &schema.TableSchema{Columns: []schema.Column{{Name: "cursor", DataType: schema.TypeString}}}

	err := p.validateExistingDestinationSchemaConstraints(tableSchema, "cursor", config.StrategyDeleteInsert)

	if err == nil || !strings.Contains(err.Error(), "stored as a LOB") {
		t.Fatalf("expected incompatible LOB error, got %v", err)
	}
	if err := p.validateExistingDestinationSchemaConstraints(tableSchema, "cursor", config.StrategyMerge); err != nil {
		t.Fatalf("merge should use the constrained staging schema: %v", err)
	}
}

func TestEvolveSchemaIfNeededBuildsAbstractPlanForSchemaEvolver(t *testing.T) {
	destSchema := tschema(
		"events",
		tcol("id", schema.TypeInt64),
	)
	sourceSchema := tschema(
		"events",
		tcol("id", schema.TypeInt64),
		tcol("age", schema.TypeInt64),
	)
	sourceSchema.IncrementalKey = "age"
	p := &Pipeline{
		config: &config.IngestConfig{
			DestTable: "events",
		},
		dest: &mockSchemaEvolutionDestination{
			mockDestination: mockDestination{
				tableSchema: destSchema,
				scheme:      "schema_evolver_without_dialect",
			},
		},
	}

	plan, err := p.evolveSchemaIfNeeded(context.Background(), "events", sourceSchema, config.StrategyAppend)
	if err != nil {
		t.Fatalf("evolveSchemaIfNeeded() error = %v", err)
	}
	if plan == nil || plan.FinalSchema == nil {
		t.Fatal("expected final schema plan")
	}
	if plan.Table != "events" {
		t.Fatalf("plan table = %q, want events", plan.Table)
	}
	if plan.FinalSchema.IncrementalKey != "age" {
		t.Fatalf("final schema incremental key = %q, want age", plan.FinalSchema.IncrementalKey)
	}
	if !plan.HasChanges() {
		t.Fatal("expected abstract comparison changes")
	}
	if len(plan.Comparison.Changes) != 1 || plan.Comparison.Changes[0].Type != schemaevolution.ChangeAddColumn {
		t.Fatalf("unexpected plan comparison: %#v", plan.Comparison)
	}

	gotColumns := plan.FinalSchema.ColumnNames()
	assertColumns(t, "columns", gotColumns, []string{"id", "age"})
}

func TestEvolveSchemaIfNeededFreezeAddsIngestrColumns(t *testing.T) {
	destSchema := tschema("events", tcol("id", schema.TypeInt64))
	sourceSchema := tschema(
		"events",
		tcol("id", schema.TypeInt64),
		tcol(naming.IngestrLoadedAtColumn, schema.TypeTimestampTZ),
		tcol(naming.IngestrRunIDColumn, schema.TypeString),
	)
	p := &Pipeline{
		config: &config.IngestConfig{DestTable: "events", SchemaContract: "freeze"},
		dest: &mockSchemaEvolutionDestination{mockDestination: mockDestination{
			tableSchema: destSchema,
			scheme:      "schema_evolver_without_dialect",
		}},
	}

	plan, err := p.evolveSchemaIfNeeded(t.Context(), "events", sourceSchema, config.StrategyAppend)
	require.NoError(t, err)
	require.NotNil(t, plan)
	require.True(t, plan.HasChanges())
	require.Len(t, plan.Comparison.Changes, 2)
	assertColumns(t, "columns", plan.FinalSchema.ColumnNames(), []string{"id", naming.IngestrLoadedAtColumn, naming.IngestrRunIDColumn})
}

type checkingSchemaEvolutionDestination struct {
	*mockSchemaEvolutionDestination
	load schemaevolution.SchemaEvolutionLoad
}

func (d *checkingSchemaEvolutionDestination) CheckSchemaEvolution(_ context.Context, load schemaevolution.SchemaEvolutionLoad) error {
	d.load = load
	return errors.New("refused")
}

func TestEvolveSchemaIfNeededChecksWithTheDestination(t *testing.T) {
	for _, tt := range []struct {
		name          string
		sourceURI     string
		deletedColumn bool
		cdc           bool
	}{
		{name: "table", sourceURI: "postgres://localhost/db"},
		{name: "copy of a CDC table", sourceURI: "postgres://localhost/db", deletedColumn: true},
		{name: "CDC", sourceURI: "postgres+cdc://localhost/db", deletedColumn: true, cdc: true},
		{name: "CDC without the deleted column", sourceURI: "postgres+cdc://localhost/db", cdc: true},
		{name: "change tracking without the deleted column", sourceURI: "mssql+ct://localhost/db", cdc: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sourceSchema := tschema("events", tcol("id", schema.TypeInt64), tcol("age", schema.TypeInt64))
			destSchema := tschema("events", tcol("id", schema.TypeInt64), tcol("age", schema.TypeInt32))
			if tt.deletedColumn {
				sourceSchema.Columns = append(sourceSchema.Columns, tcol(destination.CDCDeletedColumn, schema.TypeBoolean))
			}
			dest := &checkingSchemaEvolutionDestination{mockSchemaEvolutionDestination: &mockSchemaEvolutionDestination{
				mockDestination: mockDestination{tableSchema: destSchema, scheme: "checking"},
			}}
			p := &Pipeline{config: &config.IngestConfig{SourceURI: tt.sourceURI, DestTable: "events", SchemaContract: "discard_row"}, dest: dest}

			_, err := p.evolveSchemaIfNeeded(t.Context(), "events", sourceSchema, config.StrategyMerge)
			require.EqualError(t, err, "refused")
			require.Equal(t, "events", dest.load.Table)
			require.Equal(t, schemaevolution.ContractDiscardRow, dest.load.Contract)
			require.Equal(t, config.StrategyMerge, dest.load.Strategy)
			require.Equal(t, tt.cdc, dest.load.CDC)
			require.True(t, dest.load.Comparison.HasChanges)
		})
	}
}

func TestEvolveSchemaIfNeededDoesNotRelaxPrimaryKeyNullability(t *testing.T) {
	destSchema := &schema.TableSchema{Columns: []schema.Column{{
		Name: "ID", DataType: schema.TypeInt64, Nullable: false,
	}}}
	sourceSchema := &schema.TableSchema{
		Columns:     []schema.Column{{Name: "id", DataType: schema.TypeInt64, Nullable: true}},
		PrimaryKeys: []string{"id"},
	}
	p := &Pipeline{
		config: &config.IngestConfig{DestTable: "events"},
		dest: &mockSchemaEvolutionDestination{mockDestination: mockDestination{
			tableSchema: destSchema,
			scheme:      "schema_evolver_without_dialect",
		}},
	}

	plan, err := p.evolveSchemaIfNeeded(context.Background(), "events", sourceSchema, config.StrategyMerge)
	require.NoError(t, err)
	require.NotNil(t, plan)
	require.False(t, plan.HasChanges())
}

func TestEvolveSchemaIfNeededUsesDestinationTypeNormalization(t *testing.T) {
	destSchema := &schema.TableSchema{Columns: []schema.Column{{Name: "active", DataType: schema.TypeInt64}}}
	sourceSchema := &schema.TableSchema{Columns: []schema.Column{{Name: "active", DataType: schema.TypeBoolean}}}
	dest := &normalizingMockSchemaEvolutionDestination{mockSchemaEvolutionDestination: &mockSchemaEvolutionDestination{
		mockDestination: mockDestination{tableSchema: destSchema, scheme: "normalizing"},
	}}
	p := &Pipeline{config: &config.IngestConfig{DestTable: "events"}, dest: dest}

	plan, err := p.evolveSchemaIfNeeded(context.Background(), "events", sourceSchema, config.StrategyAppend)
	require.NoError(t, err)
	require.NotNil(t, plan)
	require.False(t, plan.HasChanges())
}

func TestEvolveSchemaIfNeededPreservesMSSQLPrimaryKeyLength(t *testing.T) {
	destSchema := &schema.TableSchema{Columns: []schema.Column{{
		Name: "attachment_key", DataType: schema.TypeString, MaxLength: 450, IsPrimaryKey: true,
	}}}
	sourceSchema := &schema.TableSchema{Columns: []schema.Column{{
		Name: "attachment_key", DataType: schema.TypeString, Nullable: true,
	}}}
	dest := &normalizingMockSchemaEvolutionDestination{mockSchemaEvolutionDestination: &mockSchemaEvolutionDestination{
		mockDestination: mockDestination{tableSchema: destSchema, scheme: "mssql"},
	}}
	p := &Pipeline{config: &config.IngestConfig{DestTable: "attachment_inventory", SchemaContract: "freeze"}, dest: dest}

	plan, err := p.evolveSchemaIfNeeded(t.Context(), "attachment_inventory", sourceSchema, config.StrategyMerge)
	require.NoError(t, err)
	require.NotNil(t, plan)
	require.False(t, plan.HasChanges())
	require.Equal(t, 450, plan.FinalSchema.Columns[0].MaxLength)
	require.False(t, plan.FinalSchema.Columns[0].Nullable)
}

func TestNamingConsistency(t *testing.T) {
	camelCaseSourceSchema := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "Id", DataType: schema.TypeString},
			{Name: "CreatedDate", DataType: schema.TypeTimestampTZ},
			{Name: "LastModifiedDate", DataType: schema.TypeTimestampTZ},
			{Name: "OpportunityId", DataType: schema.TypeString},
		},
		PrimaryKeys: []string{"Id"},
	}

	snakeCaseSourceSchema := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeString},
			{Name: "created_date", DataType: schema.TypeTimestampTZ},
			{Name: "last_modified_date", DataType: schema.TypeTimestampTZ},
			{Name: "opportunity_id", DataType: schema.TypeString},
		},
		PrimaryKeys: []string{"id"},
	}

	ingestrSnakeCaseDest := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeString},
			{Name: "created_date", DataType: schema.TypeTimestampTZ},
			{Name: "last_modified_date", DataType: schema.TypeTimestampTZ},
			{Name: "opportunity_id", DataType: schema.TypeString},
			{Name: "_dlt_load_id", DataType: schema.TypeString},
			{Name: "_dlt_id", DataType: schema.TypeString},
		},
	}

	snakeCaseDest := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeString},
			{Name: "created_date", DataType: schema.TypeTimestampTZ},
			{Name: "last_modified_date", DataType: schema.TypeTimestampTZ},
			{Name: "opportunity_id", DataType: schema.TypeString},
		},
	}

	camelCaseDest := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "Id", DataType: schema.TypeString},
			{Name: "CreatedDate", DataType: schema.TypeTimestampTZ},
			{Name: "LastModifiedDate", DataType: schema.TypeTimestampTZ},
			{Name: "OpportunityId", DataType: schema.TypeString},
		},
	}

	snakeCaseExpected := []string{"id", "created_date", "last_modified_date", "opportunity_id"}
	camelCaseExpected := []string{"Id", "CreatedDate", "LastModifiedDate", "OpportunityId"}

	// Replace: ingestr table exists, then replaced — should keep snake_case across runs
	t.Run("replace/ingestr then default naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{ingestrSnakeCaseDest, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: ""},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
	})

	// Replace: ingestr table exists, auto naming — should detect snake_case both runs
	t.Run("replace/ingestr then auto naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{ingestrSnakeCaseDest, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: "auto"},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
	})

	// Replace: explicit direct should ignore ingestr dest and keep original column names
	t.Run("replace/explicit direct ignores ingestr dest", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{ingestrSnakeCaseDest, camelCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: "direct"},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), camelCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), camelCaseExpected)
	})

	// Replace: no table exists on first run, default naming uses snake_case
	t.Run("replace/no existing table default naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{nil, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: ""},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
	})

	// Replace: no table exists on first run with auto, falls back to snake_case
	t.Run("replace/no existing table auto naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{nil, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: "auto"},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
	})

	// Replace: explicit snake_case always converts regardless of dest
	t.Run("replace/explicit snake_case", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{nil, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: "snake_case"},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
	})

	// Replace: 3 consecutive runs after ingestr — naming must stay consistent
	t.Run("replace/three consecutive runs after ingestr", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{ingestrSnakeCaseDest, snakeCaseDest, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: ""},
			dest:   dest,
		}
		for i := 1; i <= 3; i++ {
			assertColumns(t, runLabel(i), simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		}
	})

	// Merge: ingestr table, then metadata columns removed — should still detect snake_case
	t.Run("merge/ingestr then default naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{ingestrSnakeCaseDest, ingestrSnakeCaseDest, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: ""},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run3", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
	})

	// Merge: ingestr table with auto naming — detects snake_case consistently
	t.Run("merge/ingestr then auto naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{ingestrSnakeCaseDest, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: "auto"},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
	})

	t.Run("merge/default naming honors destination convention", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{camelCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: ""},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), camelCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), camelCaseExpected)
	})

	// Merge: 3 consecutive runs with auto naming after ingestr
	t.Run("merge/three consecutive runs auto naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{ingestrSnakeCaseDest, ingestrSnakeCaseDest, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: "auto"},
			dest:   dest,
		}
		for i := 1; i <= 3; i++ {
			assertColumns(t, runLabel(i), simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		}
	})

	// Append: ingestr table, then metadata columns removed — should still detect snake_case
	t.Run("append/ingestr then default naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{ingestrSnakeCaseDest, ingestrSnakeCaseDest, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: ""},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run3", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
	})

	// Append: no table on first run, default naming uses snake_case
	t.Run("append/no existing table default naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{nil, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: ""},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
	})

	// Source already snake_case with ingestr dest — no renaming needed
	t.Run("snake_case source/ingestr dest default naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{ingestrSnakeCaseDest, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: ""},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, snakeCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, snakeCaseSourceSchema), snakeCaseExpected)
	})

	// Source already snake_case, no dest, auto naming — stays snake_case
	t.Run("snake_case source/no dest auto naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{nil, snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: "auto"},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, snakeCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, snakeCaseSourceSchema), snakeCaseExpected)
	})

	// camelCase dest without ingestr metadata, default naming — converts to snake_case
	t.Run("camelCase dest no ingestr columns/default naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{snakeCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: ""},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), snakeCaseExpected)
	})

	// camelCase dest without ingestr metadata, auto naming — should detect direct
	t.Run("camelCase dest no ingestr columns/auto naming", func(t *testing.T) {
		dest := &mutableMockDestination{
			schemas: []*schema.TableSchema{camelCaseDest, camelCaseDest},
		}
		p := &Pipeline{
			config: &config.IngestConfig{DestTable: "t", SchemaNaming: "auto"},
			dest:   dest,
		}
		assertColumns(t, "run1", simulateRun(t, p, camelCaseSourceSchema), camelCaseExpected)
		assertColumns(t, "run2", simulateRun(t, p, camelCaseSourceSchema), camelCaseExpected)
	})
}

type mockSourceTable struct {
	fakeKnownSchemaTable
	pks            []string
	incrementalKey string
	strategy       config.IncrementalStrategy
}

func (t *mockSourceTable) PrimaryKeys() []string                { return t.pks }
func (t *mockSourceTable) IncrementalKey() string               { return t.incrementalKey }
func (t *mockSourceTable) Strategy() config.IncrementalStrategy { return t.strategy }

type incrementalitySource struct {
	fakeKnownSchemaSource
	handlesIncrementality bool
}

func (s *incrementalitySource) HandlesIncrementality() bool { return s.handlesIncrementality }

type streamingIncrementalitySource struct {
	incrementalitySource
	defaultStrategy config.IncrementalStrategy
}

func (*streamingIncrementalitySource) SupportsStreaming() bool { return true }
func (s *streamingIncrementalitySource) DefaultStreamingStrategy() config.IncrementalStrategy {
	return s.defaultStrategy
}

func TestResolveIncrementality(t *testing.T) {
	tests := []struct {
		name                  string
		handlesIncrementality bool
		cfg                   *config.IngestConfig
		table                 *mockSourceTable
		schemaPKs             []string
		wantStrategy          config.IncrementalStrategy
		wantPKs               []string
		wantIncrementalKey    string
	}{
		// === Track 1: source handles incrementality ===
		{
			name:                  "track1: source strategy and incremental key win",
			handlesIncrementality: true,
			cfg: &config.IngestConfig{
				IncrementalStrategy: config.StrategyReplace,
				IncrementalKey:      "user_key",
			},
			table: &mockSourceTable{
				pks:            []string{"source_pk"},
				incrementalKey: "updated_at",
				strategy:       config.StrategyMerge,
			},
			wantStrategy:       config.StrategyMerge,
			wantPKs:            []string{"source_pk"},
			wantIncrementalKey: "updated_at",
		},
		{
			name:                  "track1: user PKs override source PKs",
			handlesIncrementality: true,
			cfg: &config.IngestConfig{
				IncrementalStrategy: config.StrategyReplace,
				PrimaryKeys:         []string{"user_pk"},
			},
			table: &mockSourceTable{
				pks:            []string{"source_pk"},
				incrementalKey: "updated_at",
				strategy:       config.StrategyMerge,
			},
			wantStrategy:       config.StrategyMerge,
			wantPKs:            []string{"user_pk"},
			wantIncrementalKey: "updated_at",
		},
		{
			name:                  "track1: full refresh overrides source strategy",
			handlesIncrementality: true,
			cfg: &config.IngestConfig{
				IncrementalStrategy: config.StrategyReplace,
				FullRefresh:         true,
			},
			table: &mockSourceTable{
				pks:            []string{"id"},
				incrementalKey: "updated_at",
				strategy:       config.StrategyMerge,
			},
			wantStrategy:       config.StrategyReplace,
			wantPKs:            []string{"id"},
			wantIncrementalKey: "updated_at",
		},

		// === Track 2: framework handles incrementality ===
		{
			name:                  "track2: user strategy wins over table",
			handlesIncrementality: false,
			cfg: &config.IngestConfig{
				IncrementalStrategy: config.StrategyMerge,
				IncrementalKey:      "created_at",
				PrimaryKeys:         []string{"user_pk"},
			},
			table: &mockSourceTable{
				pks:            []string{"table_pk"},
				incrementalKey: "table_key",
				strategy:       config.StrategyAppend,
			},
			wantStrategy:       config.StrategyMerge,
			wantPKs:            []string{"user_pk"},
			wantIncrementalKey: "created_at",
		},
		{
			name:                  "track2: falls back to table PKs when user provides none",
			handlesIncrementality: false,
			cfg: &config.IngestConfig{
				IncrementalStrategy: config.StrategyReplace,
			},
			table: &mockSourceTable{
				pks:      []string{"auto_pk"},
				strategy: config.StrategyReplace,
			},
			wantStrategy:       config.StrategyReplace,
			wantPKs:            []string{"auto_pk"},
			wantIncrementalKey: "",
		},
		{
			name:                  "track2: falls back to table incremental key when user provides none",
			handlesIncrementality: false,
			cfg: &config.IngestConfig{
				IncrementalStrategy: config.StrategyDeleteInsert,
			},
			table: &mockSourceTable{
				pks:            []string{"id"},
				incrementalKey: "modified_at",
				strategy:       config.StrategyReplace,
			},
			wantStrategy:       config.StrategyDeleteInsert,
			wantPKs:            []string{"id"},
			wantIncrementalKey: "modified_at",
		},
		{
			name:                  "track2: schema PKs used when table has none",
			handlesIncrementality: false,
			cfg: &config.IngestConfig{
				IncrementalStrategy: config.StrategyReplace,
			},
			table: &mockSourceTable{
				strategy: config.StrategyReplace,
			},
			schemaPKs:          []string{"schema_pk"},
			wantStrategy:       config.StrategyReplace,
			wantPKs:            []string{"schema_pk"},
			wantIncrementalKey: "",
		},
		{
			name:                  "track2: user PKs override schema PKs",
			handlesIncrementality: false,
			cfg: &config.IngestConfig{
				IncrementalStrategy: config.StrategyMerge,
				PrimaryKeys:         []string{"user_pk"},
			},
			table: &mockSourceTable{
				pks:      []string{"table_pk"},
				strategy: config.StrategyReplace,
			},
			schemaPKs:          []string{"schema_pk"},
			wantStrategy:       config.StrategyMerge,
			wantPKs:            []string{"user_pk"},
			wantIncrementalKey: "",
		},
		{
			name:                  "track2: full refresh overrides user strategy",
			handlesIncrementality: false,
			cfg: &config.IngestConfig{
				IncrementalStrategy: config.StrategyMerge,
				PrimaryKeys:         []string{"id"},
				FullRefresh:         true,
			},
			table: &mockSourceTable{
				pks:      []string{"table_pk"},
				strategy: config.StrategyAppend,
			},
			wantStrategy:       config.StrategyReplace,
			wantPKs:            []string{"id"},
			wantIncrementalKey: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := &incrementalitySource{handlesIncrementality: tt.handlesIncrementality}
			require.Equal(t, tt.wantStrategy, resolveStrategy(tt.cfg, src, tt.table))
			require.Equal(t, tt.wantPKs, resolveTablePrimaryKeys(tt.cfg.PrimaryKeys, tt.schemaPKs, tt.table.PrimaryKeys(), false))
			require.Equal(t, tt.wantIncrementalKey, resolveIncrementalKey(tt.cfg, src, tt.table))
		})
	}
}

func TestCanScopeDelete(t *testing.T) {
	plain := &config.IngestConfig{}
	withPredicate := &config.IngestConfig{IncrementalPredicate: "day > 1"}

	require.True(t, canScopeDelete(plain, postgresdest.NewPostgresDestination()))
	require.True(t, canScopeDelete(withPredicate, postgresdest.NewPostgresDestination()))
	require.True(t, canScopeDelete(plain, redshift.NewRedshiftDestination()))
	require.False(t, canScopeDelete(withPredicate, redshift.NewRedshiftDestination()), "merge honors the predicate on Redshift, delete+insert doesn't")
	require.False(t, canScopeDelete(plain, starrocks.NewStarRocksDestination()))
}

func TestResolveStrategyStreamingAndCDC(t *testing.T) {
	plain := &incrementalitySource{}
	streaming := &streamingIncrementalitySource{defaultStrategy: config.StrategyAppend}
	mergeStreaming := &streamingIncrementalitySource{defaultStrategy: config.StrategyMerge}
	for _, tc := range []struct {
		name string
		src  source.Source
		cfg  config.IngestConfig
		pks  []string
		want config.IncrementalStrategy
	}{
		{name: "stream defaults to source preference", src: streaming, cfg: config.IngestConfig{Stream: true}, want: config.StrategyAppend},
		{name: "stream default is not always append", src: mergeStreaming, cfg: config.IngestConfig{Stream: true}, want: config.StrategyMerge},
		{name: "batch ignores streaming preference", src: streaming, want: ""},
		{name: "non-streaming source has no default", src: plain, cfg: config.IngestConfig{Stream: true}, want: ""},
		{name: "explicit strategy beats stream default", src: streaming, cfg: config.IngestConfig{Stream: true, IncrementalStrategy: config.StrategyMerge}, want: config.StrategyMerge},
		{name: "stream refresh preserves ongoing strategy", src: streaming, cfg: config.IngestConfig{Stream: true, FullRefresh: true}, want: config.StrategyAppend},
		{name: "CDC streaming refresh uses merge", src: plain, cfg: config.IngestConfig{SourceURI: "postgres+cdc://db", Stream: true, FullRefresh: true}, pks: []string{"id"}, want: config.StrategyMerge},
		{name: "keyless CDC streaming refresh uses append", src: plain, cfg: config.IngestConfig{SourceURI: "postgres+cdc://db", Stream: true, FullRefresh: true}, want: config.StrategyAppend},
		{name: "CDC empty defaults to merge", src: plain, cfg: config.IngestConfig{SourceURI: "postgres+cdc://db"}, pks: []string{"id"}, want: config.StrategyMerge},
		{name: "CDC replace becomes merge", src: plain, cfg: config.IngestConfig{SourceURI: "postgres+cdc://db", IncrementalStrategy: config.StrategyReplace}, pks: []string{"id"}, want: config.StrategyMerge},
		{name: "keyless CDC defaults to append", src: plain, cfg: config.IngestConfig{SourceURI: "postgres+cdc://db"}, want: config.StrategyAppend},
		{name: "keyless CDC replace becomes append", src: plain, cfg: config.IngestConfig{SourceURI: "postgres+cdc://db", IncrementalStrategy: config.StrategyReplace}, want: config.StrategyAppend},
		{name: "user key enables CDC merge", src: plain, cfg: config.IngestConfig{SourceURI: "postgres+cdc://db", PrimaryKeys: []string{"user_id"}}, want: config.StrategyMerge},
		{name: "explicit CDC append is preserved", src: plain, cfg: config.IngestConfig{SourceURI: "postgres+cdc://db", IncrementalStrategy: config.StrategyAppend}, pks: []string{"id"}, want: config.StrategyAppend},
		{name: "CDC refresh beats merge default", src: plain, cfg: config.IngestConfig{SourceURI: "postgres+cdc://db", FullRefresh: true}, pks: []string{"id"}, want: config.StrategyReplace},
		{name: "keyless CDC refresh beats append default", src: plain, cfg: config.IngestConfig{SourceURI: "postgres+cdc://db", FullRefresh: true}, want: config.StrategyReplace},
		{name: "ordinary source keeps replace", src: plain, cfg: config.IngestConfig{SourceURI: "postgres://db", IncrementalStrategy: config.StrategyReplace}, pks: []string{"id"}, want: config.StrategyReplace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, resolveStrategy(&tc.cfg, tc.src, &mockSourceTable{pks: tc.pks}))
		})
	}
}

type mergeOnlySource struct{ connHoldingSource }

func (s *mergeOnlySource) HandlesIncrementality() bool { return true }
func (s *mergeOnlySource) GetTable(context.Context, source.TableRequest) (source.SourceTable, error) {
	return &mergeOnlyTable{s.table}, nil
}

type mergeOnlyTable struct{ *connHoldingTable }

func (*mergeOnlyTable) Strategy() config.IncrementalStrategy { return config.StrategyMerge }

func TestRunWarnsWhenSourceOverridesStrategy(t *testing.T) {
	for _, tt := range []struct {
		name        string
		requested   config.IncrementalStrategy
		explicit    bool
		fullRefresh bool
		userDecides bool
		wantUsed    config.IncrementalStrategy
		wantWarning bool
	}{
		{name: "source overrides request", requested: config.StrategyDeleteInsert, explicit: true, wantUsed: config.StrategyMerge, wantWarning: true},
		{name: "explicit replace is still a request", requested: config.StrategyReplace, explicit: true, wantUsed: config.StrategyMerge, wantWarning: true},
		{name: "default replace is not a request", requested: config.StrategyReplace, wantUsed: config.StrategyMerge},
		{name: "request matches source", requested: config.StrategyMerge, explicit: true, wantUsed: config.StrategyMerge},
		{name: "full refresh is the user's choice", requested: config.StrategyDeleteInsert, explicit: true, fullRefresh: true, wantUsed: config.StrategyReplace},
		{name: "source honours request", requested: config.StrategyAppend, explicit: true, userDecides: true, wantUsed: config.StrategyAppend},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := connHoldingSource{table: &connHoldingTable{
				tableSchema: &schema.TableSchema{
					Name: "items",
					Columns: []schema.Column{
						{Name: "id", DataType: schema.TypeInt64},
						{Name: "name", DataType: schema.TypeString, Nullable: true},
					},
					PrimaryKeys: []string{"id"},
				},
				batches: 1,
				rowsPer: 1,
				alloc:   memory.NewCheckedAllocator(memory.NewGoAllocator()),
			}}
			internalregistry.RegisterSource([]string{"strategyoverride"}, func() any {
				if tt.userDecides {
					return &base
				}
				return &mergeOnlySource{base}
			})
			out := captureWarnings(t)

			cfg := config.DefaultConfig()
			cfg.SourceURI = "strategyoverride://source"
			cfg.SourceTable = "items"
			cfg.DestURI = "sqlite:///" + filepath.Join(t.TempDir(), "dest.db")
			cfg.DestTable = "items"
			cfg.IncrementalStrategy = tt.requested
			cfg.IncrementalStrategyExplicit = tt.explicit
			cfg.FullRefresh = tt.fullRefresh
			require.NoError(t, New(cfg).Run(t.Context()))

			require.Regexp(t, `Incremental Strategy:\S* `+regexp.QuoteMeta(string(tt.wantUsed))+`\n`, out.String())
			if tt.wantWarning {
				require.Contains(t, out.String(), fmt.Sprintf("using %q instead of the requested %q", tt.wantUsed, tt.requested))
			} else {
				require.NotContains(t, out.String(), "instead of the requested")
			}
		})
	}
}

func TestRunMultiTableWarnsWhenCDCOverridesStrategy(t *testing.T) {
	oldSource, err := internalregistry.Default.GetSourceConstructor("mongodb+cdc")
	require.NoError(t, err)
	defer internalregistry.Default.RegisterSource([]string{"mongodb+cdc"}, oldSource)
	internalregistry.Default.RegisterSource([]string{"mongodb+cdc"}, func() any {
		return &staticMultiTableSource{tables: []source.SourceTableInfo{{
			Name:        "items",
			Schema:      &schema.TableSchema{Name: "items", Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
			PrimaryKeys: []string{"id"},
		}}}
	})

	for _, explicit := range []bool{true, false} {
		t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
			out := captureWarnings(t)
			cfg := config.DefaultConfig()
			cfg.SourceURI = "mongodb+cdc://source/db"
			cfg.DestURI = "sqlite:///" + filepath.Join(t.TempDir(), "dest.db")
			cfg.IncrementalStrategy = config.StrategyReplace
			cfg.IncrementalStrategyExplicit = explicit
			require.ErrorContains(t, New(cfg).Run(t.Context()), "ReadAll must not run")

			require.Regexp(t, `Incremental Strategy:\S* merge\n`, out.String())
			if explicit {
				require.Contains(t, out.String(), `using "merge" instead of the requested "replace"`)
			} else {
				require.NotContains(t, out.String(), "instead of the requested")
			}
		})
	}
}

func TestCDCSlotSuffix(t *testing.T) {
	// Deterministic: same input always produces same output
	s1 := cdcSlotSuffix("sqlite:///tmp/a.db")
	s2 := cdcSlotSuffix("sqlite:///tmp/a.db")
	if s1 != s2 {
		t.Errorf("cdcSlotSuffix not deterministic: %q != %q", s1, s2)
	}

	// 20 hex characters
	if len(s1) != 20 {
		t.Errorf("cdcSlotSuffix length = %d, want 20", len(s1))
	}

	// Different URIs produce different suffixes
	s3 := cdcSlotSuffix("sqlite:///tmp/b.db")
	if s1 == s3 {
		t.Errorf("cdcSlotSuffix(%q) == cdcSlotSuffix(%q), want different", "sqlite:///tmp/a.db", "sqlite:///tmp/b.db")
	}
	if cdcSlotSuffix("postgres://warehouse/db?application_name=cdc3463") == cdcSlotSuffix("postgres://warehouse/db?application_name=cdc9341") {
		t.Fatal("80-bit slot suffix retained a known 24-bit collision")
	}
	legacy := legacyCDCSlotSuffix("sqlite:///tmp/a.db")
	if len(legacy) != 6 {
		t.Fatalf("legacy slot suffix length = %d, want 6", len(legacy))
	}
	wantLegacy := sha256.Sum256([]byte("sqlite:///tmp/a.db"))
	if legacy != fmt.Sprintf("%x", wantLegacy[:3]) {
		t.Fatalf("legacy slot suffix = %q, want raw-destination 24-bit hash", legacy)
	}
}

func TestCDCStateConnectorID(t *testing.T) {
	base := &config.IngestConfig{
		SourceURI:   "postgres+cdc://user:old@db.example/app?publication=pub&mode=batch",
		DestURI:     "postgres://loader:old@warehouse.example/analytics",
		SourceTable: "public.orders",
		DestTable:   "raw.orders",
	}
	resolved := source.ConnectorIdentity{
		Database:  "postgres\x00db.example:5432\x00app",
		Connector: "postgres\x00db.example:5432\x00app\x00pub\x00",
	}

	rotated := *base
	rotated.SourceURI = "postgres+cdc://user:new@db.example/app?mode=stream&publication=pub&binary=true"
	rotated.DestURI = "postgres://loader:new@warehouse.example/analytics"
	if got, want := resolvedCDCStateConnectorID(&rotated, resolved, ""), resolvedCDCStateConnectorID(base, resolved, ""); got != want {
		t.Fatalf("credential/runtime option changes changed connector ID: got %s want %s", got, want)
	}

	aliased := *base
	aliased.SourceURI = "postgresql+cdc://other@DB.EXAMPLE:5432/app?publication=pub&mode=stream"
	aliased.DestURI = "postgresql://different@WAREHOUSE.EXAMPLE:5432/analytics"
	if got, want := resolvedCDCStateConnectorID(&aliased, resolved, ""), resolvedCDCStateConnectorID(base, resolved, ""); got != want {
		t.Fatalf("scheme/default-port aliases changed connector ID: got %s want %s", got, want)
	}

	otherSlotIdentity := resolved
	otherSlotIdentity.Connector += "another_slot"
	if resolvedCDCStateConnectorID(base, otherSlotIdentity, "") == resolvedCDCStateConnectorID(base, resolved, "") {
		t.Fatal("different replication slots must not share CDC state")
	}

	explicitA := *base
	explicitA.SourceURI += "&state_id=connector-a"
	explicitRotated := explicitA
	explicitRotated.SourceURI = "postgres+cdc://other:new@db.example/app?state_id=connector-a&mode=stream&binary=true&discover_interval=10s"
	if got, want := resolvedCDCStateConnectorID(&explicitRotated, resolved, ""), resolvedCDCStateConnectorID(&explicitA, resolved, ""); got != want {
		t.Fatalf("explicit state identity changed within one source database: got %s want %s", got, want)
	}
	explicitPort := explicitA
	explicitPort.SourceURI = "postgresql+cdc://other@DB.EXAMPLE:5432/app?state_id=connector-a"
	if got, want := resolvedCDCStateConnectorID(&explicitPort, resolved, ""), resolvedCDCStateConnectorID(&explicitA, resolved, ""); got != want {
		t.Fatalf("explicit state identity changed for default port alias: got %s want %s", got, want)
	}

	otherDatabaseIdentity := resolved
	otherDatabaseIdentity.Database = "postgres\x00db.example:5432\x00other_db"
	otherDatabaseIdentity.Connector = otherDatabaseIdentity.Database + "\x00pub\x00"
	if resolvedCDCStateConnectorID(&explicitA, otherDatabaseIdentity, "") == resolvedCDCStateConnectorID(&explicitA, resolved, "") {
		t.Fatal("matching explicit state_id values on different source databases must not share identity")
	}
	explicitB := explicitA
	explicitB.SourceURI = strings.Replace(explicitA.SourceURI, "connector-a", "connector-b", 1)
	suffixA := cdcSlotSuffix(canonicalCDCStateURI(explicitA.DestURI) + "\x00" + resolvedCDCStateConnectorID(&explicitA, resolved, ""))
	suffixB := cdcSlotSuffix(canonicalCDCStateURI(explicitB.DestURI) + "\x00" + resolvedCDCStateConnectorID(&explicitB, resolved, ""))
	if suffixA == suffixB {
		t.Fatal("distinct explicit state identities share an automatic slot suffix")
	}
	rotatedSuffix := cdcSlotSuffix(canonicalCDCStateURI(rotated.DestURI) + "\x00" + resolvedCDCStateConnectorID(&rotated, resolved, ""))
	baseSuffix := cdcSlotSuffix(canonicalCDCStateURI(base.DestURI) + "\x00" + resolvedCDCStateConnectorID(base, resolved, ""))
	if rotatedSuffix != baseSuffix {
		t.Fatal("credential rotation changed the automatic slot suffix")
	}

	implicitDestAlice := *base
	implicitDestAlice.DestURI = "postgres://alice@warehouse.example"
	implicitDestBob := implicitDestAlice
	implicitDestBob.DestURI = "postgres://bob@warehouse.example"
	if resolvedCDCStateConnectorID(&implicitDestAlice, resolved, "") == resolvedCDCStateConnectorID(&implicitDestBob, resolved, "") {
		t.Fatal("destination URIs with different implicit PostgreSQL databases share a connector ID")
	}
}

func TestCDCConnectorIDTableNamingIdentity(t *testing.T) {
	base := &config.IngestConfig{
		SourceURI: "postgres+cdc://user@db.example/app?dest_schema=foo_cdc",
		DestURI:   "postgres://loader@warehouse.example/analytics",
	}
	identity := source.ConnectorIdentity{Database: "source-db", Connector: "source-connector"}

	explicitDefault := *base
	explicitDefault.CDCTableNaming = config.TableNamingSchemaTable
	if got, want := resolvedCDCStateConnectorID(&explicitDefault, identity, ""), resolvedCDCStateConnectorID(base, identity, ""); got != want {
		t.Fatalf("explicit default table naming changed the connector ID: got %s want %s", got, want)
	}
	if got, want := genericCDCConnectorID(&explicitDefault), genericCDCConnectorID(base); got != want {
		t.Fatalf("explicit default table naming changed the generic connector ID: got %s want %s", got, want)
	}

	tableMode := *base
	tableMode.CDCTableNaming = config.TableNamingTable
	if resolvedCDCStateConnectorID(&tableMode, identity, "") == resolvedCDCStateConnectorID(base, identity, "") {
		t.Fatal("table naming mode must not resume the flattened connector's state")
	}
	if genericCDCConnectorID(&tableMode) == genericCDCConnectorID(base) {
		t.Fatal("table naming mode must not resume the flattened generic connector's state")
	}
}

func TestCDCStateConnectorIDDistinguishesEffectiveUnqualifiedDestination(t *testing.T) {
	cfg := &config.IngestConfig{
		SourceURI:   "postgres+cdc://reader@source/app",
		DestURI:     "postgres://loader@warehouse/analytics",
		SourceTable: "public.orders",
		DestTable:   "orders",
	}
	identity := source.ConnectorIdentity{Database: "source-db", Connector: "source-connector"}
	first := resolvedCDCStateConnectorID(cfg, identity, "analytics\x00alice\x00orders")
	second := resolvedCDCStateConnectorID(cfg, identity, "analytics\x00bob\x00orders")
	if first == second {
		t.Fatal("different effective destination schemas share a connector ID")
	}
	if first == resolvedCDCStateConnectorID(cfg, identity, "") {
		t.Fatal("effective destination namespace was not added to the connector ID")
	}

	dest := &canonicalIdentityDestination{identity: "canonical-target"}
	got, err := managedCDCDestinationIdentity(t.Context(), dest, cfg.DestTable)
	require.NoError(t, err)
	require.Equal(t, "canonical-target", got)
	require.Equal(t, 1, dest.calls)

	cfg.DestTable = "raw.orders"
	got, err = managedCDCDestinationIdentity(t.Context(), dest, cfg.DestTable)
	require.NoError(t, err)
	require.Equal(t, "canonical-target", got)
	require.Equal(t, 2, dest.calls)

	qualifiedA := *cfg
	qualifiedA.DestTable = "raw.orders"
	qualifiedB := *cfg
	qualifiedB.DestTable = `"raw"."orders"`
	first = resolvedCDCStateConnectorID(&qualifiedA, identity, "canonical-target")
	second = resolvedCDCStateConnectorID(&qualifiedB, identity, "canonical-target")
	require.Equal(t, first, second, "equivalent qualified targets must share a connector ID")
}

func TestMultiTableCDCConnectorIDIncludesNormalizedDestinationNamespace(t *testing.T) {
	base := &config.IngestConfig{
		SourceURI: "postgres+cdc://reader@source/app?publication=pub&dest_schema=Landing_A",
		DestURI:   "postgres://loader@warehouse/analytics",
	}
	identity := source.ConnectorIdentity{Database: "source-db", Connector: "source-connector"}
	dest := &canonicalIdentityDestination{}

	targetA := managedCDCDestinationTarget(base, dest)
	canonicalA, err := managedCDCDestinationIdentity(t.Context(), dest, targetA)
	require.NoError(t, err)
	idA := resolvedCDCStateConnectorID(base, identity, canonicalA)
	require.Equal(t, "Landing_A.__ingestr_cdc_namespace__", targetA)
	require.Equal(t, "landing_a.__ingestr_cdc_namespace__", canonicalA)

	equivalent := *base
	equivalent.SourceURI = strings.Replace(base.SourceURI, "Landing_A", "landing_a", 1)
	targetEquivalent := managedCDCDestinationTarget(&equivalent, dest)
	canonicalEquivalent, err := managedCDCDestinationIdentity(t.Context(), dest, targetEquivalent)
	require.NoError(t, err)
	require.Equal(t, idA, resolvedCDCStateConnectorID(&equivalent, identity, canonicalEquivalent),
		"equivalent destination namespaces must share connector state and slot identity")

	other := *base
	other.SourceURI = strings.Replace(base.SourceURI, "Landing_A", "landing_b", 1)
	targetB := managedCDCDestinationTarget(&other, dest)
	canonicalB, err := managedCDCDestinationIdentity(t.Context(), dest, targetB)
	require.NoError(t, err)
	idB := resolvedCDCStateConnectorID(&other, identity, canonicalB)
	require.NotEqual(t, idA, idB, "different dest_schema mappings must not share connector state or slots")
	require.NotEqual(t,
		cdcSlotSuffix(canonicalCDCStateURI(base.DestURI)+"\x00"+idA),
		cdcSlotSuffix(canonicalCDCStateURI(other.DestURI)+"\x00"+idB),
		"different dest_schema mappings must not share automatic PostgreSQL slots")
}

func TestMySQLCDCConnectorIDIgnoresOperationalXALimits(t *testing.T) {
	base := &config.IngestConfig{
		SourceURI:   "mysql+cdc://reader@source/app?server_id=11&xa_buffer_limit=100&xa_buffer_bytes_limit=10000&xa_pending_limit=2",
		SourceTable: "orders",
		DestURI:     "mysql://loader@warehouse/analytics",
		DestTable:   "orders",
	}
	changed := *base
	changed.SourceURI = "mysql+cdc://reader@source/app?server_id=22&xa_buffer_limit=1000&xa_buffer_bytes_limit=20000&xa_pending_limit=20"

	require.Equal(t, genericCDCConnectorID(base), genericCDCConnectorID(&changed))
}

func TestDroppedColumnsPKFiltering(t *testing.T) {
	tests := []struct {
		name           string
		primaryKeys    []string
		droppedColumns map[string]bool
		wantPKs        []string
	}{
		{
			name:           "no dropped columns",
			primaryKeys:    []string{"id", "name"},
			droppedColumns: nil,
			wantPKs:        []string{"id", "name"},
		},
		{
			name:           "PK references dropped column",
			primaryKeys:    []string{"campaign_id", "adsquad_id", "start_time"},
			droppedColumns: map[string]bool{"adsquad_id": true},
			wantPKs:        []string{"campaign_id", "start_time"},
		},
		{
			name:           "all PKs dropped",
			primaryKeys:    []string{"a", "b"},
			droppedColumns: map[string]bool{"a": true, "b": true},
			wantPKs:        nil,
		},
		{
			name:           "no PKs defined",
			primaryKeys:    nil,
			droppedColumns: map[string]bool{"a": true},
			wantPKs:        nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Pipeline{
				droppedColumns: tt.droppedColumns,
			}

			pks := p.filterDroppedPKs(tt.primaryKeys)

			if len(pks) != len(tt.wantPKs) {
				t.Fatalf("PKs = %v, want %v", pks, tt.wantPKs)
			}
			for i, want := range tt.wantPKs {
				if pks[i] != want {
					t.Errorf("PK[%d] = %q, want %q", i, pks[i], want)
				}
			}
		})
	}
}

func tcol(name string, dt schema.DataType) schema.Column {
	return schema.Column{Name: name, DataType: dt, Nullable: true}
}

func tschema(name string, cols ...schema.Column) *schema.TableSchema {
	return &schema.TableSchema{Name: name, Columns: cols}
}

func arrowFieldNames(s *arrow.Schema) []string {
	out := make([]string, s.NumFields())
	for i, f := range s.Fields() {
		out[i] = f.Name
	}
	return out
}

// Case 1: identical source and dest schemas, target equals dest's order,
// types come from dest.
func TestBuildBufferReaderTarget_NoDriftIdenticalOrder(t *testing.T) {
	p := &Pipeline{}
	src := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
		tcol("age", schema.TypeInt32),
	)
	dest := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
		tcol("age", schema.TypeInt32),
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"id", "name", "age"})
	if got.Field(0).Type.ID() != arrow.PrimitiveTypes.Int64.ID() {
		t.Errorf("field 0 type = %s, want int64", got.Field(0).Type)
	}
	if got.Field(1).Type.ID() != arrow.BinaryTypes.String.ID() {
		t.Errorf("field 1 type = %s, want string", got.Field(1).Type)
	}
	if got.Field(2).Type.ID() != arrow.PrimitiveTypes.Int32.ID() {
		t.Errorf("field 2 type = %s, want int32", got.Field(2).Type)
	}
}

// source-only columns reach destSchema via the evolve phase (ChangeAddColumn);
// when destSchema doesn't carry them, this function drops them.
func TestBuildBufferReaderTarget_SourceOnlyColumnIsDropped(t *testing.T) {
	p := &Pipeline{}
	src := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
		tcol("email", schema.TypeString),
	)
	dest := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"id", "name"})
}

func TestRemoveSCD2MetadataColumns_CaseInsensitive(t *testing.T) {
	got := removeSCD2MetadataColumns(tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("_SCD_VALID_FROM", schema.TypeTimestampTZ),
		tcol("_scd_valid_to", schema.TypeTimestampTZ),
		tcol("_Scd_Is_Current", schema.TypeBoolean),
		tcol("name", schema.TypeString),
	))

	assertColumns(t, "columns", got.ColumnNames(), []string{"id", "name"})
}

func TestAddLoadTimestampColumnCreatesNullableColumn(t *testing.T) {
	got := addLoadTimestampColumn(tschema("users", tcol("id", schema.TypeInt64)))

	if len(got.Columns) != 2 {
		t.Fatalf("len(columns) = %d, want 2", len(got.Columns))
	}
	col := got.Columns[1]
	if col.Name != "_ingestr_loaded_at" {
		t.Fatalf("load timestamp column name = %q", col.Name)
	}
	if col.DataType != schema.TypeTimestampTZ {
		t.Fatalf("load timestamp type = %v, want %v", col.DataType, schema.TypeTimestampTZ)
	}
	if !col.Nullable {
		t.Fatal("load timestamp column should be nullable")
	}
}

func TestAddLoadTimestampColumnKeepsExistingNameButMakesNullable(t *testing.T) {
	existing := schema.Column{
		Name:     "_INGESTR_LOADED_AT",
		DataType: schema.TypeString,
		Nullable: false,
	}
	got := addLoadTimestampColumn(tschema("users", tcol("id", schema.TypeInt64), existing))

	col := got.Columns[1]
	if col.Name != existing.Name {
		t.Fatalf("load timestamp column name = %q, want %q", col.Name, existing.Name)
	}
	if col.DataType != schema.TypeTimestampTZ {
		t.Fatalf("load timestamp type = %v, want %v", col.DataType, schema.TypeTimestampTZ)
	}
	if !col.Nullable {
		t.Fatal("existing load timestamp column should be treated as nullable")
	}
}

func TestAddRunIDColumnCreatesNullableStringColumn(t *testing.T) {
	got := addRunIDColumn(tschema("users", tcol("id", schema.TypeInt64)))

	if len(got.Columns) != 2 {
		t.Fatalf("len(columns) = %d, want 2", len(got.Columns))
	}
	col := got.Columns[1]
	if col.Name != "_ingestr_run_id" {
		t.Fatalf("run id column name = %q", col.Name)
	}
	if col.DataType != schema.TypeString {
		t.Fatalf("run id type = %v, want %v", col.DataType, schema.TypeString)
	}
	if !col.Nullable {
		t.Fatal("run id column should be nullable")
	}
}

func TestAddRunIDColumnKeepsExistingNameButMakesNullableString(t *testing.T) {
	existing := schema.Column{
		Name:     "_INGESTR_RUN_ID",
		DataType: schema.TypeInt64,
		Nullable: false,
	}
	got := addRunIDColumn(tschema("users", tcol("id", schema.TypeInt64), existing))

	col := got.Columns[1]
	if col.Name != existing.Name {
		t.Fatalf("run id column name = %q, want %q", col.Name, existing.Name)
	}
	if col.DataType != schema.TypeString {
		t.Fatalf("run id type = %v, want %v", col.DataType, schema.TypeString)
	}
	if !col.Nullable {
		t.Fatal("existing run id column should be treated as nullable")
	}
}

func TestRemoveRunIDColumn(t *testing.T) {
	got := removeRunIDColumn(tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("_ingestr_run_id", schema.TypeString),
		tcol("name", schema.TypeString),
	))

	assertColumns(t, "columns", got.ColumnNames(), []string{"id", "name"})
}

func TestPreserveSourceCDCColumnTypes(t *testing.T) {
	ingest := tschema(
		"items",
		tcol("id", schema.TypeInt64),
		tcol("_cdc_deleted", schema.TypeInt64),
		tcol("_cdc_lsn", schema.TypeString),
		tcol("_cdc_unchanged_cols", schema.TypeString),
		tcol("value", schema.TypeString),
	)
	source := tschema(
		"items",
		tcol("id", schema.TypeInt64),
		tcol("_cdc_deleted", schema.TypeBoolean),
		tcol("_cdc_lsn", schema.TypeString),
		tcol("_cdc_unchanged_cols", schema.TypeString),
		tcol("value", schema.TypeInt64),
	)

	got := destination.PreserveSourceCDCColumnTypes(ingest, source)

	types := map[string]schema.DataType{}
	for _, col := range got.Columns {
		types[col.Name] = col.DataType
	}
	if types["_cdc_deleted"] != schema.TypeBoolean {
		t.Fatalf("_cdc_deleted type = %v, want %v", types["_cdc_deleted"], schema.TypeBoolean)
	}
	if types["value"] != schema.TypeString {
		t.Fatalf("value type = %v, want destination-aligned string", types["value"])
	}
}

func TestPreserveLogicalPrimaryKeys(t *testing.T) {
	ingest := tschema(
		"items",
		tcol("id", schema.TypeString),
		tcol("value", schema.TypeString),
	)
	source := tschema(
		"items",
		tcol("id", schema.TypeString),
		tcol("value", schema.TypeString),
	)
	source.PrimaryKeys = []string{"id"}

	got := preserveLogicalPrimaryKeys(ingest, source)

	if len(got.PrimaryKeys) != 1 || got.PrimaryKeys[0] != "id" {
		t.Fatalf("primary keys = %v, want [id]", got.PrimaryKeys)
	}
	if len(ingest.PrimaryKeys) != 0 {
		t.Fatalf("input schema was mutated: %v", ingest.PrimaryKeys)
	}
}

func TestMarkPrimaryKeyColumns(t *testing.T) {
	tableSchema := tschema(
		"items",
		tcol("id", schema.TypeString),
		tcol("value", schema.TypeString),
	)
	tableSchema.PrimaryKeys = []string{"id"}

	markPrimaryKeyColumns(tableSchema)

	if !tableSchema.Columns[0].IsPrimaryKey {
		t.Fatal("id should be marked as primary key")
	}
	if tableSchema.Columns[1].IsPrimaryKey {
		t.Fatal("non-key column should not be marked as primary key")
	}
}

func TestStrategyUsesLogicalPrimaryKeys(t *testing.T) {
	if strategyUsesLogicalPrimaryKeys(config.StrategyAppend) {
		t.Fatal("append should not preserve logical primary keys for destination prepare")
	}
	for _, strategy := range []config.IncrementalStrategy{
		config.StrategyReplace,
		config.StrategyMerge,
		config.StrategyDeleteInsert,
		config.StrategySCD2,
	} {
		if !strategyUsesLogicalPrimaryKeys(strategy) {
			t.Fatalf("%s should preserve logical primary keys", strategy)
		}
	}
}

func TestBuildBufferReaderTarget_OrderFollowsDest(t *testing.T) {
	p := &Pipeline{}
	src := tschema(
		"users",
		tcol("email", schema.TypeString),
		tcol("age", schema.TypeInt32),
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
	)
	dest := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
		tcol("age", schema.TypeInt32),
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"id", "name", "age"})
}

// Case 4a: dest has an ingestr metadata column NOT in source. It must be
// SKIPPED in the target. IngestrColumnFiller adds it downstream; including
// it here would cause a duplicate.
func TestBuildBufferReaderTarget_SkipsIngestrMetadataColumn(t *testing.T) {
	p := &Pipeline{}
	src := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
	)
	dest := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
		tcol("_dlt_load_id", schema.TypeString),
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"id", "name"})
}

func TestBuildBufferReaderTarget_SkipsLoadTimestampColumn(t *testing.T) {
	p := &Pipeline{}
	src := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
	)
	dest := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
		tcol("_ingestr_loaded_at", schema.TypeTimestampTZ),
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"id", "name"})
}

func TestSetupIngestrColumnsDoesNotFillLoadTimestamp(t *testing.T) {
	p := &Pipeline{
		config: &config.IngestConfig{DestTable: "users"},
		dest: &mockDestination{tableSchema: tschema(
			"users",
			tcol("id", schema.TypeInt64),
			tcol("_ingestr_loaded_at", schema.TypeTimestampTZ),
		)},
	}
	src := tschema("users", tcol("id", schema.TypeInt64))

	got, err := p.setupIngestrColumns(context.Background(), src)
	if err != nil {
		t.Fatalf("setupIngestrColumns() error = %v", err)
	}
	if got != nil {
		t.Fatalf("setupIngestrColumns() returned schema with columns %v, want nil", got.ColumnNames())
	}
	if p.ingestrColumnFiller != nil {
		t.Fatal("load timestamp column must not use IngestrColumnFiller")
	}
}

func TestBuildBufferReaderTarget_SkipsRunIDColumn(t *testing.T) {
	p := &Pipeline{}
	src := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
	)
	dest := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
		tcol("_ingestr_run_id", schema.TypeString),
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"id", "name"})
}

func TestSetupIngestrColumnsDoesNotFillRunID(t *testing.T) {
	p := &Pipeline{
		config: &config.IngestConfig{DestTable: "users"},
		dest: &mockDestination{tableSchema: tschema(
			"users",
			tcol("id", schema.TypeInt64),
			tcol("_ingestr_run_id", schema.TypeString),
		)},
	}
	src := tschema("users", tcol("id", schema.TypeInt64))

	got, err := p.setupIngestrColumns(context.Background(), src)
	if err != nil {
		t.Fatalf("setupIngestrColumns() error = %v", err)
	}
	if got != nil {
		t.Fatalf("setupIngestrColumns() returned schema with columns %v, want nil", got.ColumnNames())
	}
	if p.ingestrColumnFiller != nil {
		t.Fatal("run id column must not use IngestrColumnFiller")
	}
}

// Case 4b: dest has a NON-ingestr column NOT in source (soft-removed under
// evolve mode). It MUST be included in the target so the buffer reader
// null-fills it; staging then gets the column with NULLs, MERGE inserts NULL
// into the dest column for new rows.
func TestBuildBufferReaderTarget_IncludesSoftRemovedColumn(t *testing.T) {
	p := &Pipeline{}
	src := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
	)
	dest := tschema(
		"users",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
		tcol("email", schema.TypeString), // soft-removed from source
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"id", "name", "email"})
	if !got.Field(2).Nullable {
		t.Errorf("soft-removed column must be nullable")
	}
}

// Case 5: dest type differs from source type. Target uses dest's type so the
// buffer reader casts batches to the staging-table column type.
func TestBuildBufferReaderTarget_UsesDestTypes(t *testing.T) {
	p := &Pipeline{}
	src := tschema(
		"events",
		tcol("id", schema.TypeInt64),
		tcol("created_at", schema.TypeTimestamp), // source: TIMESTAMP
	)
	dest := tschema(
		"events",
		tcol("id", schema.TypeInt64),
		tcol("created_at", schema.TypeString), // dest: STRING
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	if got.Field(1).Name != "created_at" {
		t.Errorf("field 1 name = %q, want created_at", got.Field(1).Name)
	}
	if got.Field(1).Type.ID() != arrow.BinaryTypes.String.ID() {
		t.Errorf("field 1 type = %s, want string", got.Field(1).Type)
	}
}

// Case 6: a ColumnRenamer bridges source camelCase names to dest snake_case.
// Field names in the target stay as SOURCE names (to match buffer files), but
// type lookup goes through the rename map to find the dest column.
func TestBuildBufferReaderTarget_HonorsRenamer(t *testing.T) {
	p := &Pipeline{
		columnRenamer: transformer.NewColumnRenamer(map[string]string{
			"userId":    "user_id",
			"createdAt": "created_at",
		}),
	}
	src := tschema(
		"users",
		tcol("userId", schema.TypeInt64),
		tcol("createdAt", schema.TypeTimestamp),
	)
	dest := tschema(
		"users",
		tcol("user_id", schema.TypeInt64),
		tcol("created_at", schema.TypeString), // wider dest type
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"userId", "createdAt"})
	if got.Field(1).Type.ID() != arrow.BinaryTypes.String.ID() {
		t.Errorf("field 1 type = %s, want string", got.Field(1).Type)
	}
}

func TestBuildBufferReaderTarget_KeepsAliasesForCanonicalDuplicate(t *testing.T) {
	p := &Pipeline{
		columnRenamer: transformer.NewColumnRenamer(map[string]string{
			"userId": "user_id",
			"UserID": "user_id",
		}),
	}
	src := tschema(
		"users",
		tcol("_id", schema.TypeInt64),
		tcol("userId", schema.TypeInt64),
		tcol("user_id", schema.TypeInt64),
		tcol("UserID", schema.TypeInt64),
	)
	dest := tschema(
		"users",
		tcol("_id", schema.TypeInt64),
		tcol("user_id", schema.TypeInt64),
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"_id", "userId", "user_id", "UserID"})
}

func TestBuildSourceSchemaCaster_ProjectsAndCastsToSourceSchema(t *testing.T) {
	p := &Pipeline{}
	sourceSchema := tschema(
		"events",
		tcol("id", schema.TypeInt64),
		tcol("count", schema.TypeInt64),
	)

	caster := p.buildSourceSchemaCaster(sourceSchema)
	if caster == nil {
		t.Fatal("expected source schema caster")
	}

	mem := memory.NewGoAllocator()
	idBuilder := array.NewInt64Builder(mem)
	idBuilder.Append(7)
	idArr := idBuilder.NewArray()
	idBuilder.Release()
	defer idArr.Release()

	extraBuilder := array.NewStringBuilder(mem)
	extraBuilder.Append("drop me")
	extraArr := extraBuilder.NewArray()
	extraBuilder.Release()
	defer extraArr.Release()

	countBuilder := array.NewStringBuilder(mem)
	countBuilder.Append("42")
	countArr := countBuilder.NewArray()
	countBuilder.Release()
	defer countArr.Release()

	input := array.NewRecordBatch(
		arrow.NewSchema([]arrow.Field{
			{Name: "id", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
			{Name: "extra", Type: arrow.BinaryTypes.String, Nullable: true},
			{Name: "count", Type: arrow.BinaryTypes.String, Nullable: true},
		}, nil),
		[]arrow.Array{idArr, extraArr, countArr},
		1,
	)
	defer input.Release()

	got, err := caster.Transform(input)
	if err != nil {
		t.Fatalf("Transform() error = %v", err)
	}
	defer got.Release()

	assertColumns(t, "fields", arrowFieldNames(got.Schema()), []string{"id", "count"})
	if got.Column(1).DataType().ID() != arrow.INT64 {
		t.Fatalf("count type = %s, want int64", got.Column(1).DataType())
	}
	countCol, ok := got.Column(1).(*array.Int64)
	if !ok {
		t.Fatalf("count column type = %T, want *array.Int64", got.Column(1))
	}
	if got := countCol.Value(0); got != 42 {
		t.Fatalf("count = %d, want 42", got)
	}
}

func TestApplyColumnMapping_DedupesCanonicalColumns(t *testing.T) {
	p := &Pipeline{}
	src := tschema(
		"users",
		tcol("_id", schema.TypeInt64),
		tcol("userId", schema.TypeInt32),
		tcol("user_id", schema.TypeInt64),
		tcol("UserID", schema.TypeInt64),
	)
	src.PrimaryKeys = []string{"userId", "UserID"}

	p.applyColumnMapping(src, map[string]string{
		"userId": "user_id",
		"UserID": "user_id",
	})

	assertColumns(t, "columns", src.ColumnNames(), []string{"_id", "user_id"})
	assertColumns(t, "primary keys", src.PrimaryKeys, []string{"user_id"})
	if got := src.Columns[1].DataType; got != schema.TypeInt64 {
		t.Fatalf("user_id type = %v, want %v", got, schema.TypeInt64)
	}
}

func TestNormalizeMultiTableInfoComposesNamingAndShortening(t *testing.T) {
	const longSource = "configurationDataWithANameThatExceedsThePostgresDestinationIdentifierLimitByFar"
	p := &Pipeline{
		config: &config.IngestConfig{SchemaNaming: "snake_case"},
		dest:   &mockDestination{scheme: "postgres"},
	}
	original := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeInt64, IsPrimaryKey: true},
			{Name: "configData", DataType: schema.TypeJSON, Nullable: true},
			{Name: longSource, DataType: schema.TypeString, Nullable: true},
			{Name: destination.CDCLSNColumn, DataType: schema.TypeString},
			{Name: destination.CDCDeletedColumn, DataType: schema.TypeBoolean},
			{Name: destination.CDCSyncedAtColumn, DataType: schema.TypeTimestampTZ},
			{Name: destination.CDCUnchangedColsColumn, DataType: schema.TypeString},
		},
		PrimaryKeys: []string{"id"},
	}

	normalized, renamer, err := p.normalizeMultiTableInfo(context.Background(), source.SourceTableInfo{
		Name: "public.items", Schema: original, PrimaryKeys: []string{"id"},
	}, "public.items")
	require.NoError(t, err)
	require.NotNil(t, renamer)
	require.Equal(t, "configData", original.Columns[1].Name, "normalization must not mutate the source-owned schema")
	require.Equal(t, "config_data", normalized.Schema.Columns[1].Name)
	require.Equal(t, destination.CDCUnchangedColsColumn, normalized.Schema.Columns[len(normalized.Schema.Columns)-1].Name)

	finalLong := renamer.Mapping()[longSource]
	require.NotEmpty(t, finalLong)
	require.LessOrEqual(t, len(finalLong), destination.MaxIdentifierLength("postgres"))
	require.Equal(t, finalLong, normalized.Schema.Columns[2].Name)

	dataBuilder := array.NewStringBuilder(memory.DefaultAllocator)
	dataBuilder.AppendNull()
	longBuilder := array.NewStringBuilder(memory.DefaultAllocator)
	longBuilder.AppendNull()
	markerBuilder := array.NewStringBuilder(memory.DefaultAllocator)
	markerBuilder.Append(fmt.Sprintf(`["configData","%s"]`, longSource))
	data := dataBuilder.NewArray()
	longData := longBuilder.NewArray()
	markers := markerBuilder.NewArray()
	dataBuilder.Release()
	longBuilder.Release()
	markerBuilder.Release()
	batch := array.NewRecordBatch(arrow.NewSchema([]arrow.Field{
		{Name: "configData", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: longSource, Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: destination.CDCUnchangedColsColumn, Type: arrow.BinaryTypes.String},
	}, nil), []arrow.Array{data, longData, markers}, 1)
	data.Release()
	longData.Release()
	markers.Release()
	defer batch.Release()

	transformed, err := renamer.Transform(batch)
	require.NoError(t, err)
	defer transformed.Release()
	require.Equal(t, "config_data", transformed.Schema().Field(0).Name)
	require.Equal(t, finalLong, transformed.Schema().Field(1).Name)
	require.Equal(t, fmt.Sprintf(`["config_data","%s"]`, finalLong), transformed.Column(2).(*array.String).Value(0))
}

func TestNormalizeMultiTableInfoPropagatesRenamedPrimaryKeysToSchema(t *testing.T) {
	p := &Pipeline{
		config: &config.IngestConfig{SchemaNaming: "snake_case"},
		dest:   &mockDestination{scheme: "postgres"},
	}
	original := &schema.TableSchema{Columns: []schema.Column{
		{Name: "eventId", DataType: schema.TypeInt64},
		{Name: "payload", DataType: schema.TypeString},
	}}

	normalized, _, err := p.normalizeMultiTableInfo(context.Background(), source.SourceTableInfo{
		Name: "public.events", Schema: original, PrimaryKeys: []string{"eventId"},
	}, "public.events")
	require.NoError(t, err)
	require.Equal(t, []string{"event_id"}, normalized.PrimaryKeys)
	require.Equal(t, []string{"event_id"}, normalized.Schema.PrimaryKeys)
	require.True(t, normalized.Schema.Columns[0].IsPrimaryKey)
	require.Empty(t, original.PrimaryKeys)
	require.False(t, original.Columns[0].IsPrimaryKey)
}

func TestNormalizeMultiTableInfoRejectsCDCMetadataCollision(t *testing.T) {
	p := &Pipeline{
		config: &config.IngestConfig{SchemaNaming: "snake_case"},
		dest:   &mockDestination{scheme: "postgres"},
	}
	table := source.SourceTableInfo{Name: "public.items", Schema: &schema.TableSchema{Columns: []schema.Column{
		{Name: "_cdcLSN", DataType: schema.TypeString},
		{Name: destination.CDCLSNColumn, DataType: schema.TypeString},
	}}}

	_, _, err := p.normalizeMultiTableInfo(context.Background(), table, "public.items")
	require.ErrorContains(t, err, "reserved CDC metadata column")
}

// Case 7: realistic evolve scenario.
func TestBuildBufferReaderTarget_EvolveScenario(t *testing.T) {
	p := &Pipeline{}
	// Source order can be anything — we only care about names.
	src := tschema(
		"orders",
		tcol("age", schema.TypeInt64),
		tcol("email", schema.TypeString), // new
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
		tcol("score", schema.TypeInt64),
	)

	dest := tschema(
		"orders",
		tcol("age", schema.TypeInt64),
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
		tcol("score", schema.TypeInt64),
		tcol("email", schema.TypeString), // added by Compare.ChangeAddColumn
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"age", "id", "name", "score", "email"})
}

func TestBuildBufferReaderTarget_CaseInsensitiveMatch(t *testing.T) {
	p := &Pipeline{}
	src := tschema(
		"orders",
		tcol("id", schema.TypeInt64),
		tcol("name", schema.TypeString),
	)
	dest := tschema(
		"orders",
		tcol("ID", schema.TypeInt64),
		tcol("NAME", schema.TypeString),
	)

	got, _ := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"id", "name"})
}

func TestValidatePartitionBy(t *testing.T) {
	tableSchema := &schema.TableSchema{Columns: []schema.Column{{Name: "ts"}, {Name: "amount_usdx"}}}
	tests := []struct {
		partitionBy string
		normalized  string
		wantErr     string
	}{
		{"ts", "ts", ""},
		{"TIMESTAMP_TRUNC(ts, HOUR)", "TIMESTAMP_TRUNC(ts, HOUR)", ""},
		{"Amount (USD)", "amount_usdx", ""},
		{"WEEK(ts)", "week_tsx", `partition-by "WEEK(ts)" is neither a supported expression (unsupported partition_by expression`},
	}
	for _, tt := range tests {
		cfg := config.DefaultConfig()
		cfg.DestURI = "bigquery://project/dataset"
		cfg.PartitionBy = tt.normalized

		err := validatePartitionBy(cfg, tt.partitionBy, tableSchema)
		if tt.wantErr == "" {
			require.NoError(t, err, tt.partitionBy)
		} else {
			require.ErrorContains(t, err, tt.wantErr, tt.partitionBy)
		}
	}
}

func TestApplyPartitionNaming(t *testing.T) {
	tests := []struct {
		name            string
		convention      naming.Convention
		destURI         string
		partitionBy     string
		clusterBy       []string
		schemaPartition string
		sourceColumns   []string
		wantPartitionBy string
		wantClusterBy   []string
	}{
		{
			name:            "configured partition_by normalized to snake_case",
			convention:      naming.SnakeCase,
			partitionBy:     "updatedAt",
			wantPartitionBy: "updated_at",
		},
		{
			name:            "configured partition_by untouched under direct naming",
			convention:      naming.Direct,
			partitionBy:     "updatedAt",
			wantPartitionBy: "updatedAt",
		},
		{
			name:            "source-provided partition column normalized as fallback",
			convention:      naming.SnakeCase,
			schemaPartition: "eventDate",
			wantPartitionBy: "event_date",
		},
		{
			name:            "configured partition_by wins over source-provided",
			convention:      naming.SnakeCase,
			partitionBy:     "createdAt",
			schemaPartition: "eventDate",
			wantPartitionBy: "created_at",
		},
		{
			name:            "only the column inside a partition_by expression is normalized",
			convention:      naming.SnakeCase,
			destURI:         "bigquery://project/dataset",
			partitionBy:     "TIMESTAMP_TRUNC(updatedAt, HOUR)",
			wantPartitionBy: "TIMESTAMP_TRUNC(updated_at, HOUR)",
		},
		{
			name:            "range partition_by expression keeps its bounds",
			convention:      naming.SnakeCase,
			destURI:         "bigquery://project/dataset",
			partitionBy:     "RANGE_BUCKET(customerId, GENERATE_ARRAY(0, 1000, 10))",
			wantPartitionBy: "RANGE_BUCKET(customer_id, GENERATE_ARRAY(0, 1000, 10))",
		},
		{
			name:            "iceberg bucket expression keeps its width",
			convention:      naming.SnakeCase,
			destURI:         "iceberg+hadoop://warehouse",
			partitionBy:     "bucket(16, customerId)",
			wantPartitionBy: "bucket(16, customer_id)",
		},
		{
			name:            "value that does not parse falls back to a column",
			convention:      naming.SnakeCase,
			destURI:         "bigquery://project/dataset",
			partitionBy:     "Amount (USD)",
			wantPartitionBy: "amount_usdx",
		},
		{
			name:            "fallback column stays verbatim under direct naming",
			convention:      naming.Direct,
			destURI:         "iceberg+r2://account/warehouse",
			partitionBy:     "Date (UTC)",
			wantPartitionBy: "Date (UTC)",
		},
		{
			name:            "existing column that parses as an expression stays a column",
			convention:      naming.SnakeCase,
			destURI:         "bigquery://project/dataset",
			partitionBy:     "Date (UTC)",
			sourceColumns:   []string{"Date (UTC)"},
			wantPartitionBy: "date_utcx",
		},
		{
			name:            "expression wins over a column fallback",
			convention:      naming.SnakeCase,
			destURI:         "bigquery://project/dataset",
			partitionBy:     "DATE(createdAt)",
			wantPartitionBy: "DATE(created_at)",
		},
		{
			name:            "quoted column with spaces inside an expression is normalized",
			convention:      naming.SnakeCase,
			destURI:         "iceberg+hadoop://warehouse",
			partitionBy:     `day("Event Time")`,
			wantPartitionBy: `day("event_time")`,
		},
		{
			name:          "cluster_by columns normalized to snake_case",
			convention:    naming.SnakeCase,
			clusterBy:     []string{"countryCode", "region"},
			wantClusterBy: []string{"country_code", "region"},
		},
		{
			name:          "cluster_by untouched under direct naming",
			convention:    naming.Direct,
			clusterBy:     []string{"countryCode"},
			wantClusterBy: []string{"countryCode"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.DestURI = tt.destURI
			cfg.PartitionBy = tt.partitionBy
			cfg.ClusterBy = tt.clusterBy
			tableSchema := &schema.TableSchema{PartitionBy: tt.schemaPartition}
			sourceSchema := &schema.TableSchema{}
			for _, name := range tt.sourceColumns {
				sourceSchema.Columns = append(sourceSchema.Columns, schema.Column{Name: name})
			}

			applyPartitionNaming(cfg, sourceSchema, tableSchema, naming.Get(tt.convention))

			if cfg.PartitionBy != tt.wantPartitionBy {
				t.Fatalf("PartitionBy = %q, want %q", cfg.PartitionBy, tt.wantPartitionBy)
			}
			if fmt.Sprint(cfg.ClusterBy) != fmt.Sprint(tt.wantClusterBy) {
				t.Fatalf("ClusterBy = %v, want %v", cfg.ClusterBy, tt.wantClusterBy)
			}
		})
	}
}

func TestHasIgnoredDestSchema(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		sourceURI   string
		sourceTable string
		want        bool
	}{
		{
			name:        "single table with dest_schema is ignored",
			sourceURI:   "postgres+cdc://user:pass@host:5432/db?dest_schema=analytics",
			sourceTable: "public.users",
			want:        true,
		},
		{
			name:      "multi table honours dest_schema",
			sourceURI: "postgres+cdc://user:pass@host:5432/db?dest_schema=analytics",
			want:      false,
		},
		{
			name:        "single table without dest_schema",
			sourceURI:   "postgres+cdc://user:pass@host:5432/db",
			sourceTable: "public.users",
			want:        false,
		},
		{
			name:        "empty dest_schema value",
			sourceURI:   "postgres+cdc://user:pass@host:5432/db?dest_schema=",
			sourceTable: "public.users",
			want:        false,
		},
		{
			name:        "unparseable uri",
			sourceURI:   "://not a uri",
			sourceTable: "public.users",
			want:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := hasIgnoredDestSchema(&config.IngestConfig{
				SourceURI:   tt.sourceURI,
				SourceTable: tt.sourceTable,
			})
			require.Equal(t, tt.want, got)
		})
	}
}

func TestValidateMultiTableNamespace(t *testing.T) {
	tests := []struct {
		name        string
		scheme      string
		sourceTable string
		target      string
		wantErr     string
	}{
		{
			name:    "bigquery without dataset is rejected",
			scheme:  "bigquery",
			target:  "__ingestr_cdc_namespace__",
			wantErr: "multi-table CDC to bigquery requires a dataset",
		},
		{
			name:   "bigquery with dest_schema is accepted",
			scheme: "bigquery",
			target: "raw.__ingestr_cdc_namespace__",
		},
		{
			name:    "databricks without schema is rejected",
			scheme:  "databricks",
			target:  "__ingestr_cdc_namespace__",
			wantErr: "multi-table CDC to databricks requires a schema",
		},
		{
			name:   "postgres allows unqualified names",
			scheme: "postgres",
			target: "__ingestr_cdc_namespace__",
		},
		{
			name:        "single-table mode is not checked",
			scheme:      "bigquery",
			sourceTable: "public.users",
			target:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dest := &mockDestination{scheme: tt.scheme}
			cfg := &config.IngestConfig{SourceTable: tt.sourceTable}
			err := validateMultiTableNamespace(cfg, dest, tt.target)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCDCConnectorIDIsolatesTableSubsets(t *testing.T) {
	// A subset run must not share a slot or CDC state with the all-tables run
	// against the same source and destination. Sharing would let the slot
	// advance past changes to filtered-out tables, so a later wider run would
	// resume from a position that has already skipped them; and --full-refresh
	// resets the state manager's completion markers wholesale, discarding the
	// snapshot state of every table outside the subset.
	all := &config.IngestConfig{
		SourceURI: "mysql+cdc://reader@source/app",
		DestURI:   "mysql://loader@warehouse/analytics",
	}
	subset := *all
	subset.SourceTables = []string{"users", "orders"}
	otherSubset := *all
	otherSubset.SourceTables = []string{"users", "invoices"}

	require.NotEqual(t, genericCDCConnectorID(all), genericCDCConnectorID(&subset),
		"a table subset must not share connector state with the all-tables run")
	require.NotEqual(t, genericCDCConnectorID(&subset), genericCDCConnectorID(&otherSubset),
		"different table subsets must not share connector state")

	// Order is not meaningful, so the same set must resolve to the same ID.
	reordered := *all
	reordered.SourceTables = []string{"orders", "users"}
	require.Equal(t, genericCDCConnectorID(&subset), genericCDCConnectorID(&reordered))

	require.NotEqual(t,
		cdcSlotSuffix(canonicalCDCStateURI(all.DestURI)+"\x00"+genericCDCConnectorID(all)),
		cdcSlotSuffix(canonicalCDCStateURI(subset.DestURI)+"\x00"+genericCDCConnectorID(&subset)),
		"a table subset must not share an automatic replication slot with the all-tables run")
}

func TestCDCConnectorIDUnchangedWithoutASubset(t *testing.T) {
	// Existing pipelines must keep the connector ID they have today, byte for
	// byte, or every running CDC connector would re-snapshot on upgrade. The
	// selection is appended only when there is one, so no extra separator
	// creeps into the hashed identity.
	cfg := &config.IngestConfig{
		SourceURI:   "mysql+cdc://reader@source/app",
		SourceTable: "orders",
		DestURI:     "mysql://loader@warehouse/analytics",
		DestTable:   "orders",
	}
	require.Equal(t, "", cdcSelectionIdentity(cfg))

	legacy := strings.Join([]string{
		canonicalCDCStateURI(cfg.SourceURI),
		canonicalCDCStateURI(cfg.DestURI),
		cfg.SourceTable,
		cfg.DestTable,
	}, "\x00")
	sum := sha256.Sum256([]byte(legacy))
	require.Equal(t, fmt.Sprintf("%x", sum[:8]), genericCDCConnectorID(cfg))
}

// fakeKnownSchemaSource returns a known schema and reads either from that same
// object (like Oracle, ClickHouse and the CDC sources) or from opts.Schema.
type fakeKnownSchemaSource struct {
	table *fakeKnownSchemaTable
}

func (s *fakeKnownSchemaSource) Schemes() []string { return []string{"fakeknownschema"} }

func (s *fakeKnownSchemaSource) Connect(ctx context.Context, uri string) error { return nil }

func (s *fakeKnownSchemaSource) Close(ctx context.Context) error { return nil }

func (s *fakeKnownSchemaSource) HandlesIncrementality() bool { return false }

func (s *fakeKnownSchemaSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	return s.table, nil
}

type fakeKnownSchemaTable struct {
	tableSchema    *schema.TableSchema
	readOptsSchema bool
	rows           [][]any
	readColumns    []string
	readSchema     *schema.TableSchema
}

func (t *fakeKnownSchemaTable) Name() string                         { return t.tableSchema.Name }
func (t *fakeKnownSchemaTable) PrimaryKeys() []string                { return t.tableSchema.PrimaryKeys }
func (t *fakeKnownSchemaTable) IncrementalKey() string               { return "" }
func (t *fakeKnownSchemaTable) Strategy() config.IncrementalStrategy { return "" }
func (t *fakeKnownSchemaTable) HasKnownSchema() bool                 { return true }

func (t *fakeKnownSchemaTable) GetSchema(ctx context.Context) (*schema.TableSchema, error) {
	return t.tableSchema, nil
}

func (t *fakeKnownSchemaTable) Read(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	t.readSchema = opts.Schema
	readSchema := t.tableSchema
	if t.readOptsSchema && opts.Schema != nil {
		readSchema = opts.Schema
	}
	t.readColumns = t.readColumns[:0]
	fields := make([]arrow.Field, len(readSchema.Columns))
	for i, col := range readSchema.Columns {
		t.readColumns = append(t.readColumns, col.Name)
		fields[i] = arrow.Field{Name: col.Name, Type: schema.DataTypeToArrowType(col), Nullable: true}
	}
	builder := array.NewRecordBuilder(memory.NewGoAllocator(), arrow.NewSchema(fields, nil))
	defer builder.Release()
	for _, row := range t.rows {
		for i, value := range row {
			switch v := value.(type) {
			case int64:
				builder.Field(i).(*array.Int64Builder).Append(v)
			case string:
				builder.Field(i).(*array.StringBuilder).Append(v)
			}
		}
	}
	results := make(chan source.RecordBatchResult, 1)
	results <- source.RecordBatchResult{Batch: builder.NewRecordBatch()}
	close(results)
	return results, nil
}

func newFakeKnownSchemaTable(idCol, nameCol string, readOptsSchema bool) *fakeKnownSchemaTable {
	return &fakeKnownSchemaTable{
		tableSchema: &schema.TableSchema{
			Name: "ORDERS",
			Columns: []schema.Column{
				{Name: idCol, DataType: schema.TypeInt64},
				{Name: nameCol, DataType: schema.TypeString},
			},
			PrimaryKeys: []string{idCol},
		},
		readOptsSchema: readOptsSchema,
		rows:           [][]any{{int64(1), "ann"}, {int64(2), "bob"}},
	}
}

func runFakeKnownSchemaIngest(t *testing.T, table *fakeKnownSchemaTable, destPath string, mutate func(*config.IngestConfig)) {
	t.Helper()
	src := &fakeKnownSchemaSource{table: table}
	internalregistry.RegisterSource([]string{"fakeknownschema"}, func() any { return src })
	cfg := &config.IngestConfig{
		SourceURI:           "fakeknownschema://source",
		SourceTable:         "ORDERS",
		DestURI:             "sqlite:///" + destPath,
		DestTable:           "orders",
		IncrementalStrategy: config.StrategyReplace,
	}
	if mutate != nil {
		mutate(cfg)
	}
	require.NoError(t, New(cfg).Run(context.Background()))
}

func readFakeKnownSchemaDest(t *testing.T, destPath, idCol, nameCol string) map[int64]string {
	t.Helper()
	db, err := sql.Open("sqlite", destPath)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	rows, err := db.Query(fmt.Sprintf(`SELECT %q, %q FROM orders`, idCol, nameCol))
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var name sql.NullString
		require.NoError(t, rows.Scan(&id, &name))
		require.True(t, name.Valid, "column %q arrived NULL for id %d", nameCol, id)
		out[id] = name.String
	}
	require.NoError(t, rows.Err())
	return out
}

func TestPipelineKeepsSourceColumnNamesAcrossNamingConventions(t *testing.T) {
	cases := []struct {
		name        string
		idCol       string
		nameCol     string
		naming      string
		wantIDCol   string
		wantNameCol string
	}{
		{"camelCase", "orderId", "customerName", "", "order_id", "customer_name"},
		{"PascalCase", "OrderId", "CustomerName", "", "order_id", "customer_name"},
		{"UPPER_SNAKE", "ORDER_ID", "CUSTOMER_NAME", "", "order_id", "customer_name"},
		{"spaces and punctuation", "Order Id", "customer-name", "", "order_id", "customer_name"},
		{"already snake_case", "order_id", "customer_name", "", "order_id", "customer_name"},
		{"explicit snake_case", "OrderId", "customerName", "snake_case", "order_id", "customer_name"},
		{"direct keeps names", "OrderId", "customerName", "direct", "OrderId", "customerName"},
	}
	for _, tc := range cases {
		for _, readOptsSchema := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/readOptsSchema=%v", tc.name, readOptsSchema), func(t *testing.T) {
				table := newFakeKnownSchemaTable(tc.idCol, tc.nameCol, readOptsSchema)
				table.tableSchema.IncrementalKey = tc.idCol
				destPath := filepath.Join(t.TempDir(), "dest.db")
				runFakeKnownSchemaIngest(t, table, destPath, func(cfg *config.IngestConfig) {
					cfg.SchemaNaming = tc.naming
				})

				require.Equal(t, []string{tc.idCol, tc.nameCol}, table.readColumns,
					"the source must read with its own column names")
				require.NotNil(t, table.readSchema)
				require.Equal(t, []string{tc.idCol, tc.nameCol}, table.readSchema.ColumnNames())
				require.Equal(t, []string{tc.idCol}, table.readSchema.PrimaryKeys)
				require.Equal(t, tc.idCol, table.readSchema.IncrementalKey,
					"Run must retain the schema incremental key when neither config nor table supplies one")
				require.Equal(t, tc.idCol, table.tableSchema.Columns[0].Name)
				require.Equal(t, tc.nameCol, table.tableSchema.Columns[1].Name)
				require.Equal(t, []string{tc.idCol}, table.tableSchema.PrimaryKeys)
				require.Equal(t, map[int64]string{1: "ann", 2: "bob"},
					readFakeKnownSchemaDest(t, destPath, tc.wantIDCol, tc.wantNameCol))
			})
		}
	}
}

func TestPipelineKnownSchemaRenameAndTypeOverride(t *testing.T) {
	for _, tc := range []struct {
		name       string
		columns    string
		wantCol    string
		wantIDType string
	}{
		{"naming convention", "customer_name:bigint", "customer_name", "integer"},
		{"explicit rename", "amount:bigint:customer_name", "amount", "integer"},
		{"explicit rename with another cast", "amount:bigint:customer_name,order_id:string", "amount", "text"},
	} {
		for _, readOptsSchema := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/readOptsSchema=%v", tc.name, readOptsSchema), func(t *testing.T) {
				table := newFakeKnownSchemaTable("order_id", "CustomerName", readOptsSchema)
				table.rows = [][]any{{int64(1), "42"}, {int64(2), "-17"}}
				destPath := filepath.Join(t.TempDir(), "dest.db")
				runFakeKnownSchemaIngest(t, table, destPath, func(cfg *config.IngestConfig) {
					cfg.Columns = tc.columns
				})
				require.Equal(t, []string{"order_id", "CustomerName"}, table.readColumns)
				require.Equal(t, schema.TypeString, table.tableSchema.Columns[1].DataType)
				require.Equal(t, map[int64]string{1: "42", 2: "-17"},
					readFakeKnownSchemaDest(t, destPath, "order_id", tc.wantCol))
				db, err := sql.Open("sqlite", destPath)
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				var wrongTypes int
				err = db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM orders WHERE typeof(order_id) != ? OR typeof(%q) != 'integer'`, tc.wantCol), tc.wantIDType).Scan(&wrongTypes)
				require.NoError(t, err)
				require.Zero(t, wrongTypes, "destination values must have the overridden storage types")
			})
		}
	}
}

func TestPipelineKeepsSourceColumnNamesOnRepeatedRuns(t *testing.T) {
	strategies := []config.IncrementalStrategy{config.StrategyReplace, config.StrategyMerge, config.StrategyAppend}
	for _, strategy := range strategies {
		for _, readOptsSchema := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/readOptsSchema=%v", strategy, readOptsSchema), func(t *testing.T) {
				table := newFakeKnownSchemaTable("OrderId", "CustomerName", readOptsSchema)
				destPath := filepath.Join(t.TempDir(), "dest.db")
				setStrategy := func(cfg *config.IngestConfig) { cfg.IncrementalStrategy = strategy }
				runFakeKnownSchemaIngest(t, table, destPath, setStrategy)

				// The second run auto-detects snake_case from the existing table.
				table.rows = [][]any{{int64(2), "bob-updated"}, {int64(3), "cem"}}
				if strategy == config.StrategyAppend {
					table.rows = [][]any{{int64(3), "cem"}}
				}
				runFakeKnownSchemaIngest(t, table, destPath, setStrategy)

				require.Equal(t, []string{"OrderId", "CustomerName"}, table.readColumns)
				require.Equal(t, []string{"OrderId"}, table.tableSchema.PrimaryKeys)
				got := readFakeKnownSchemaDest(t, destPath, "order_id", "customer_name")
				switch strategy {
				case config.StrategyReplace:
					require.Equal(t, map[int64]string{2: "bob-updated", 3: "cem"}, got)
				case config.StrategyMerge:
					require.Equal(t, map[int64]string{1: "ann", 2: "bob-updated", 3: "cem"}, got)
				case config.StrategyAppend:
					require.Equal(t, map[int64]string{1: "ann", 2: "bob", 3: "cem"}, got)
				}
			})
		}
	}
}

func TestApplyReverseETLNamingPinsDirect(t *testing.T) {
	tests := []struct {
		name      string
		dest      destination.Destination
		requested string
		want      string
	}{
		{"salesforce default auto", salesforce.NewSalesforceDestination(), string(naming.Auto), string(naming.Direct)},
		{"salesforce explicit snake_case", salesforce.NewSalesforceDestination(), string(naming.SnakeCase), string(naming.Direct)},
		{"salesforce explicit direct", salesforce.NewSalesforceDestination(), string(naming.Direct), string(naming.Direct)},
		// HubSpot's lowercase property names rely on snake_case folding EMAIL to email.
		{"hubspot auto untouched", hubspot.NewHubSpotDestination(), string(naming.Auto), string(naming.Auto)},
		// A warehouse destination creates its own columns, so normalization stands.
		{"warehouse untouched", duckdb.NewDuckDBDestination(), string(naming.SnakeCase), string(naming.SnakeCase)},
		{"warehouse auto untouched", duckdb.NewDuckDBDestination(), string(naming.Auto), string(naming.Auto)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.IngestConfig{SchemaNaming: tt.requested}
			if err := applyReverseETLNaming(tt.dest, cfg); err != nil {
				t.Fatalf("applyReverseETLNaming returned error: %v", err)
			}
			if cfg.SchemaNaming != tt.want {
				t.Fatalf("SchemaNaming = %q, want %q", cfg.SchemaNaming, tt.want)
			}
		})
	}
}

func TestApplyReverseETLNamingRejectsUnknownConvention(t *testing.T) {
	cfg := &config.IngestConfig{SchemaNaming: "bogus"}
	err := applyReverseETLNaming(salesforce.NewSalesforceDestination(), cfg)
	if err == nil || !strings.Contains(err.Error(), "unknown naming convention: bogus") {
		t.Fatalf("error = %v, want the unknown convention rejected", err)
	}
}

func TestCanonicalCDCStateURIIgnoresDatabricksCredentials(t *testing.T) {
	base := canonicalCDCStateURI("databricks://token:pat@host?http_path=warehouse&catalog=main")
	require.Equal(t, base, canonicalCDCStateURI("databricks://host?http_path=warehouse&catalog=main&client_id=app&client_secret=secret"))
	require.NotEqual(t, base, canonicalCDCStateURI("databricks://host?http_path=warehouse&catalog=other&client_id=app&client_secret=secret"))
}

func TestCanonicalCDCStateURIIgnoresStarRocksConnectionSettings(t *testing.T) {
	base := canonicalCDCStateURI("starrocks://root:pw@sr:9030/analytics")
	require.Equal(t, base, canonicalCDCStateURI("starrocks://other@sr:9030/analytics?http_port=8040&replication_num=1&ssl=true"))
	require.Equal(t, base, canonicalCDCStateURI("starrocks://other@sr:9030/analytics?http_port=443&http_scheme=https&replication_num=1&ssl=true"))
	require.NotEqual(t, base, canonicalCDCStateURI("starrocks://root@sr:9030/other"))
	require.Contains(t, canonicalCDCStateURI("clickhouse://u@ch:9000/db?http_port=8123"), "http_port=8123")
}

func TestCanonicalCDCStateURIDropsOracleDescriptorCredentials(t *testing.T) {
	const descriptor = "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=db)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=ORCLPDB)))"
	base := canonicalCDCStateURI("oracle://loader:old@" + descriptor)
	require.NotContains(t, base, "old")
	require.Equal(t, base, canonicalCDCStateURI("oracle://loader:rotated@"+descriptor))
	require.Equal(t, base, canonicalCDCStateURI("oracle://loader:rotated@/?dsn="+url.QueryEscape(descriptor)))
	require.NotEqual(t, base, canonicalCDCStateURI("oracle://loader:old@"+strings.Replace(descriptor, "ORCLPDB", "OTHER", 1)))
}

func TestStreamingRefreshPreservesCDCStrategyRestrictions(t *testing.T) {
	for _, sourceURI := range []string{"mysql+cdc://source/db", "mariadb+cdc://source/db", "mssql+cdc://source/db"} {
		t.Run(sourceURI, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.SourceURI = sourceURI
			cfg.Stream = true
			cfg.FullRefresh = true
			cfg.IncrementalStrategy = config.StrategyAppend
			require.ErrorContains(t, validateManagedChangeConfig(cfg), "incremental-strategy")
			cfg.IncrementalStrategy = config.StrategyMerge
			require.NoError(t, validateManagedChangeConfig(cfg))
			cfg.Stream = false
			cfg.IncrementalStrategy = config.StrategyAppend
			require.NoError(t, validateManagedChangeConfig(cfg), "batch refresh replaces rather than appends")
		})
	}
	cfg := config.DefaultConfig()
	cfg.SourceURI = "postgres+cdc://source/db"
	cfg.Stream, cfg.FullRefresh = true, true
	cfg.IncrementalStrategy = config.StrategyAppend
	require.NoError(t, validateManagedChangeConfig(cfg), "PostgreSQL keyless streams retain append support")
}

// A dest json column keeps JSON text on replay only when inference typed the
// source column string (json came from --columns or the existing table); a
// column inference itself merged to json keeps quoting its string batches.
func TestBuildBufferReaderTarget_JSONTextOnlyForInferredStrings(t *testing.T) {
	p := &Pipeline{rawInferredSchema: tschema("t", tcol("payload", schema.TypeString), tcol("doc", schema.TypeJSON))}
	src := tschema("t", tcol("payload", schema.TypeJSON), tcol("doc", schema.TypeJSON))
	dest := tschema("t", tcol("payload", schema.TypeJSON), tcol("doc", schema.TypeJSON))

	got, jsonText := p.buildBufferReaderTarget(src, dest)

	assertColumns(t, "fields", arrowFieldNames(got), []string{"payload", "doc"})
	if !jsonText("payload") {
		t.Error("payload: inferred string hinted to json should keep JSON text")
	}
	if jsonText("doc") {
		t.Error("doc: inference-merged json should keep quoting")
	}

	p.config = &config.IngestConfig{Columns: "doc:json"}
	_, jsonText = p.buildBufferReaderTarget(src, dest)
	if !jsonText("doc") {
		t.Error("doc: inference-merged json hinted by --columns should keep JSON text")
	}
}

func TestResolveInterval(t *testing.T) {
	start := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	cfg := &config.IngestConfig{IntervalStart: &start, IntervalEnd: &end}
	for _, tc := range []struct {
		name      string
		table     source.SourceTable
		wantStart *time.Time
		wantEnd   *time.Time
	}{
		{name: "interval-ignoring table has no interval", table: &source.DynamicSourceTable{TableName: "rates", TableIgnoresInterval: true}},
		{name: "regular table keeps interval", table: &source.DynamicSourceTable{TableName: "rates"}, wantStart: &start, wantEnd: &end},
		{name: "table without the interface keeps interval", table: &mockSourceTable{}, wantStart: &start, wantEnd: &end},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotStart, gotEnd := resolveInterval(cfg, tc.table, nil)
			require.Equal(t, tc.wantStart, gotStart)
			require.Equal(t, tc.wantEnd, gotEnd)
		})
	}
}

func TestResolveIntervalUnfilteredTableByKeyType(t *testing.T) {
	start := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	unfiltered := &source.DynamicSourceTable{TableName: "asset_data", TableReadsIgnoreInterval: true}
	for _, tc := range []struct {
		name         string
		table        source.SourceTable
		strategy     config.IncrementalStrategy
		keyType      schema.DataType
		keepInterval bool
	}{
		{name: "text key drops interval", table: unfiltered, strategy: config.StrategyDeleteInsert, keyType: schema.TypeString},
		{name: "integer key drops interval", table: unfiltered, strategy: config.StrategyDeleteInsert, keyType: schema.TypeInt64},
		{name: "date key keeps interval", table: unfiltered, strategy: config.StrategyDeleteInsert, keyType: schema.TypeDate, keepInterval: true},
		{name: "timestamp key keeps interval", table: unfiltered, strategy: config.StrategyDeleteInsert, keyType: schema.TypeTimestamp, keepInterval: true},
		{name: "timestamptz key keeps interval", table: unfiltered, strategy: config.StrategyDeleteInsert, keyType: schema.TypeTimestampTZ, keepInterval: true},
		{name: "merge keeps interval", table: unfiltered, strategy: config.StrategyMerge, keyType: schema.TypeString, keepInterval: true},
		{name: "filtering table keeps interval", table: &source.DynamicSourceTable{TableName: "t"}, strategy: config.StrategyDeleteInsert, keyType: schema.TypeString, keepInterval: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.IngestConfig{IntervalStart: &start, IntervalEnd: &end, IncrementalStrategy: tc.strategy, IncrementalKey: "key"}
			gotStart, gotEnd := resolveInterval(cfg, tc.table, tschema("t", tcol("other", schema.TypeTimestamp), tcol("Key", tc.keyType)))
			if tc.keepInterval {
				require.Equal(t, &start, gotStart)
				require.Equal(t, &end, gotEnd)
			} else {
				require.Nil(t, gotStart)
				require.Nil(t, gotEnd)
			}
		})
	}
}
