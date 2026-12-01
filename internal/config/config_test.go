package config

import (
	"strings"
	"testing"
	"time"
)

func TestResolveWriteNulls(t *testing.T) {
	cases := []struct {
		name          string
		reverseETL    bool
		writeNullsSet bool
		writeNulls    bool
		want          bool
	}{
		{"reverse-etl unset clears by default", true, false, false, true},
		{"reverse-etl explicit false omits", true, true, false, false},
		{"reverse-etl explicit true clears", true, true, true, true},
		{"non-reverse-etl unset passes through", false, false, false, false},
		{"non-reverse-etl value passes through", false, true, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ResolveWriteNulls(c.reverseETL, c.writeNullsSet, c.writeNulls); got != c.want {
				t.Fatalf("ResolveWriteNulls(%v,%v,%v) = %v, want %v", c.reverseETL, c.writeNullsSet, c.writeNulls, got, c.want)
			}
		})
	}
}

func TestEffectiveDestinationParallelism(t *testing.T) {
	tests := []struct {
		name string
		cfg  IngestConfig
		want int
	}{
		{
			name: "postgres default",
			cfg:  IngestConfig{DestURI: "postgres://localhost/db", ExtractParallelism: 5},
			want: 8,
		},
		{
			name: "postgres alias default",
			cfg:  IngestConfig{DestURI: "postgresql+psycopg2://localhost/db", ExtractParallelism: 5},
			want: 8,
		},
		{
			name: "explicit destination value",
			cfg:  IngestConfig{DestURI: "postgres://localhost/db", ExtractParallelism: 5, DestinationParallelism: 5},
			want: 5,
		},
		{
			name: "non-default postgres extraction",
			cfg:  IngestConfig{DestURI: "postgres://localhost/db", ExtractParallelism: 3},
			want: 3,
		},
		{
			name: "other destination",
			cfg:  IngestConfig{DestURI: "duckdb:///tmp/test.db", ExtractParallelism: 5},
			want: 5,
		},
		{
			name: "fallback",
			cfg:  IngestConfig{DestURI: "postgres://localhost/db"},
			want: 4,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.cfg.EffectiveDestinationParallelism(); got != test.want {
				t.Fatalf("EffectiveDestinationParallelism() = %d, want %d", got, test.want)
			}
		})
	}
}

func TestIngestConfigValidate_NoInferenceRequiresColumns(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SourceURI = "mongodb://localhost:27017/db"
	cfg.SourceTable = "db.users"
	cfg.DestURI = "duckdb://out.duckdb"
	cfg.NoInference = true

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if !strings.Contains(err.Error(), "columns") {
		t.Fatalf("expected columns validation error, got %v", err)
	}
}

func TestIngestConfigValidate_NoInferenceWithColumns(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SourceURI = "mongodb://localhost:27017/db"
	cfg.SourceTable = "db.users"
	cfg.DestURI = "duckdb://out.duckdb"
	cfg.Columns = "_id:string,name:string"
	cfg.NoInference = true

	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestIngestConfigValidate_RemovedTruncateInsert(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SourceURI = "postgres://localhost/db"
	cfg.SourceTable = "public.items"
	cfg.DestURI = "duckdb://out.duckdb"
	cfg.IncrementalStrategy = IncrementalStrategy("truncate+insert")

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if !strings.Contains(err.Error(), "incremental-strategy") {
		t.Fatalf("expected incremental-strategy validation error, got %v", err)
	}
	if !strings.Contains(err.Error(), `"truncate+insert" has been removed; use "replace"`) {
		t.Fatalf("expected removal message, got %v", err)
	}
}

func TestIngestConfigValidate_TableNaming(t *testing.T) {
	newCDCConfig := func() *IngestConfig {
		cfg := DefaultConfig()
		cfg.SourceURI = "postgres+cdc://localhost/db?dest_schema=foo_cdc"
		cfg.DestURI = "duckdb://out.duckdb"
		return cfg
	}

	t.Run("default passes", func(t *testing.T) {
		if err := newCDCConfig().Validate(); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
	})

	t.Run("empty passes", func(t *testing.T) {
		cfg := newCDCConfig()
		cfg.CDCTableNaming = ""
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
	})

	t.Run("table mode passes for multi-table run", func(t *testing.T) {
		cfg := newCDCConfig()
		cfg.CDCTableNaming = TableNamingTable
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
	})

	t.Run("table mode passes for a table subset", func(t *testing.T) {
		cfg := newCDCConfig()
		cfg.SourceTables = []string{"foo.a", "foo.b"}
		cfg.CDCTableNaming = TableNamingTable
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() error = %v", err)
		}
	})

	t.Run("table mode rejected for single-table run", func(t *testing.T) {
		cfg := newCDCConfig()
		cfg.SourceTable = "foo.a"
		cfg.CDCTableNaming = TableNamingTable
		err := cfg.Validate()
		if err == nil {
			t.Fatal("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "cdc-table-naming") || !strings.Contains(err.Error(), "multi-table") {
			t.Fatalf("expected cdc-table-naming multi-table error, got %v", err)
		}
	})

	t.Run("unknown value rejected", func(t *testing.T) {
		cfg := newCDCConfig()
		cfg.CDCTableNaming = TableNaming("unqualified")
		err := cfg.Validate()
		if err == nil {
			t.Fatal("expected validation error, got nil")
		}
		if !strings.Contains(err.Error(), "cdc-table-naming") || !strings.Contains(err.Error(), "invalid value") {
			t.Fatalf("expected invalid cdc-table-naming error, got %v", err)
		}
	})
}

func TestIngestConfigValidate_CDCDeleteBehavior(t *testing.T) {
	tests := []struct {
		name        string
		sourceURI   string
		behavior    CDCDeleteBehavior
		strategy    IncrementalStrategy
		fullRefresh bool
		stream      bool
		wantErr     string
	}{
		{name: "default soft", sourceURI: "postgres+cdc://localhost/db", behavior: CDCDeleteSoft},
		{name: "empty", sourceURI: "postgres+cdc://localhost/db"},
		{name: "hard for CDC", sourceURI: "postgres+cdc://localhost/db", behavior: CDCDeleteHard},
		{name: "hard for change tracking", sourceURI: "mssql+ct://localhost/db", behavior: CDCDeleteHard},
		{name: "hard with explicit merge", sourceURI: "mysql+cdc://localhost/db", behavior: CDCDeleteHard, strategy: StrategyMerge},
		{name: "hard with append", sourceURI: "postgres+cdc://localhost/db", behavior: CDCDeleteHard, strategy: StrategyAppend, wantErr: "requires the \"merge\" incremental strategy"},
		{name: "hard refresh with explicit merge", sourceURI: "postgres+cdc://localhost/db", behavior: CDCDeleteHard, strategy: StrategyMerge, fullRefresh: true},
		{name: "hard refresh with explicit replace", sourceURI: "postgres+cdc://localhost/db", behavior: CDCDeleteHard, strategy: StrategyReplace, fullRefresh: true},
		{name: "hard refresh overrides append", sourceURI: "postgres+cdc://localhost/db", behavior: CDCDeleteHard, strategy: StrategyAppend, fullRefresh: true},
		{name: "hard streaming refresh rejects append", sourceURI: "postgres+cdc://localhost/db", behavior: CDCDeleteHard, strategy: StrategyAppend, fullRefresh: true, stream: true, wantErr: "requires the \"merge\" incremental strategy"},
		{name: "hard for non-CDC source", sourceURI: "postgres://localhost/db", behavior: CDCDeleteHard, wantErr: "CDC and Change Tracking sources only"},
		{name: "soft for non-CDC source", sourceURI: "postgres://localhost/db", behavior: CDCDeleteSoft},
		{name: "unknown", sourceURI: "postgres+cdc://localhost/db", behavior: "purge", wantErr: "invalid value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SourceURI = tt.sourceURI
			cfg.DestURI = "duckdb://out.duckdb"
			cfg.SourceTable = "public.users"
			cfg.CDCDeleteBehavior = tt.behavior
			cfg.FullRefresh = tt.fullRefresh
			cfg.Stream = tt.stream
			if tt.strategy != "" {
				cfg.IncrementalStrategy = tt.strategy
				cfg.IncrementalStrategyExplicit = true
			}
			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "cdc-delete-behavior") || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected cdc-delete-behavior error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestIngestConfigValidate_IncrementalPredicateDefersStrategyValidation(t *testing.T) {
	newCfg := func() *IngestConfig {
		cfg := DefaultConfig()
		cfg.SourceURI = "duckdb:///tmp/source.duckdb"
		cfg.SourceTable = "users"
		cfg.DestURI = "bigquery://project/dataset"
		cfg.IncrementalPredicate = "t.event_date >= DATE '2026-07-01'"
		return cfg
	}

	cfg := newCfg()
	cfg.IncrementalStrategy = StrategyAppend
	cfg.IncrementalStrategyExplicit = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	cfg = newCfg()
	cfg.IncrementalStrategy = StrategyMerge
	cfg.IncrementalStrategyExplicit = true
	cfg.FullRefresh = true
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "incremental-predicate") {
		t.Fatalf("expected incremental-predicate validation error with full-refresh, got %v", err)
	}

	cfg = newCfg()
	cfg.IncrementalStrategy = StrategyMerge
	cfg.IncrementalStrategyExplicit = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	// Sources can resolve an explicit caller strategy to merge, so the pipeline
	// validates the strategy after source-table resolution.
	cfg = newCfg()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestIngestConfigValidate_Stream(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name    string
		mutate  func(c *IngestConfig)
		wantErr string
	}{
		{
			name:   "valid defaults",
			mutate: func(c *IngestConfig) {},
		},
		{
			name:   "full refresh allowed",
			mutate: func(c *IngestConfig) { c.FullRefresh = true },
		},
		{
			name:    "interval end rejected",
			mutate:  func(c *IngestConfig) { c.IntervalEnd = &now },
			wantErr: "interval-end",
		},
		{
			name:    "sql limit rejected",
			mutate:  func(c *IngestConfig) { c.SQLLimit = 100 },
			wantErr: "sql-limit",
		},
		{
			name:    "non-positive flush interval rejected",
			mutate:  func(c *IngestConfig) { c.FlushInterval = 0 },
			wantErr: "flush-interval",
		},
		{
			name:    "non-positive flush records rejected",
			mutate:  func(c *IngestConfig) { c.FlushRecords = -1 },
			wantErr: "flush-records",
		},
		{
			name:    "replace strategy rejected",
			mutate:  func(c *IngestConfig) { c.IncrementalStrategy = StrategyReplace },
			wantErr: "incremental-strategy",
		},
		{
			name:    "scd2 strategy rejected",
			mutate:  func(c *IngestConfig) { c.IncrementalStrategy = StrategySCD2 },
			wantErr: "incremental-strategy",
		},
		{
			name:   "merge strategy allowed",
			mutate: func(c *IngestConfig) { c.IncrementalStrategy = StrategyMerge },
		},
		{
			name:   "append strategy allowed",
			mutate: func(c *IngestConfig) { c.IncrementalStrategy = StrategyAppend },
		},
		{
			name:   "empty strategy allowed",
			mutate: func(c *IngestConfig) { c.IncrementalStrategy = "" },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SourceURI = "postgres+cdc://localhost:5432/db"
			cfg.DestURI = "duckdb://out.duckdb"
			cfg.Stream = true
			cfg.IncrementalStrategy = ""
			tt.mutate(cfg)

			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected validation error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestIngestConfigValidate_CDCMode(t *testing.T) {
	tests := []struct {
		name    string
		uri     string
		stream  bool
		wantErr string
	}{
		{
			name: "no mode parameter",
			uri:  "postgres+cdc://localhost:5432/db?publication=p",
		},
		{
			name: "mode=batch is a no-op",
			uri:  "postgres+cdc://localhost:5432/db?mode=batch",
		},
		{
			name:    "mode=stream without --stream is rejected",
			uri:     "postgres+cdc://localhost:5432/db?mode=stream",
			wantErr: "mode=stream is no longer supported",
		},
		{
			name:   "mode=stream with --stream is tolerated",
			uri:    "postgres+cdc://localhost:5432/db?mode=stream",
			stream: true,
		},
		{
			name:    "unknown mode is rejected",
			uri:     "mssql+cdc://example:1433/app?mode=once",
			wantErr: "invalid mode",
		},
		{
			name:    "mode is case-insensitive",
			uri:     "mongodb+cdc://localhost:27017/app?mode=STREAM",
			wantErr: "mode=stream is no longer supported",
		},
		{
			name: "mode on a non-CDC source is ignored",
			uri:  "postgres://localhost:5432/db?mode=stream",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SourceURI = tt.uri
			cfg.SourceTable = "public.users"
			cfg.DestURI = "duckdb:///tmp/out.duckdb"
			if tt.stream {
				cfg.Stream = true
				cfg.IncrementalStrategy = ""
			}

			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected validation error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestIngestConfigParsePartitionExpression(t *testing.T) {
	tests := []struct {
		destURI     string
		partitionBy string
		wantErr     bool
	}{
		{"bigquery://project/dataset", "created_at", false},
		{"bigquery://project/dataset", "TIMESTAMP_TRUNC(created_at, HOUR)", false},
		{"bigquery://project/dataset", "RANGE_BUCKET(id, GENERATE_ARRAY(0, 100, 10))", false},
		{"bigquery://project/dataset", "HOUR(created_at)", true},
		{"iceberg+r2://account/warehouse", "hour(created_at)", false},
		{"iceberg+r2://account/warehouse", "bucket(16, id)", false},
		{"iceberg+r2://account/warehouse", "TIMESTAMP_TRUNC(created_at, HOUR)", true},
		{"bigquery://project/dataset", "hour(created_at)", true},
		{"duckdb:///tmp/out.duckdb", "created_at", false},
		{"postgres://localhost/out", "DATE(created_at)", true},
		{"duckdb:///tmp/out.duckdb", "DATE(created_at)", true},
		{"ducklake://catalog.ducklake", "DATE(created_at)", true},
		{"bigquery://project/dataset", "WEEK(created_at)", true},
	}
	for _, tt := range tests {
		cfg := DefaultConfig()
		cfg.DestURI = tt.destURI

		err := cfg.ParsePartitionExpression(tt.partitionBy)
		if (err != nil) != tt.wantErr {
			t.Fatalf("ParsePartitionExpression(%s, %q) error = %v, wantErr %v", tt.destURI, tt.partitionBy, err, tt.wantErr)
		}
	}
}

func TestIngestConfigValidate_ChangeTrackingRejectsSQLLimit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SourceURI = "mssql+ct://example:1433/app"
	cfg.SourceTable = "dbo.users"
	cfg.DestURI = "duckdb:///tmp/out.duckdb"
	cfg.SQLLimit = 10

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if !strings.Contains(err.Error(), "sql-limit") {
		t.Fatalf("expected sql-limit validation error, got %v", err)
	}
}

func TestIngestConfigValidate_ExtractPartitioning(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)

	tests := []struct {
		name    string
		mutate  func(*IngestConfig)
		wantErr string
	}{
		{
			name: "valid",
		},
		{
			name:   "valid numeric interval",
			mutate: func(c *IngestConfig) { c.ExtractPartitionInterval = 0; c.ExtractPartitionNumericInterval = 1000 },
		},
		{
			name: "valid auto interval",
			mutate: func(c *IngestConfig) {
				c.ExtractPartitionInterval = 0
				c.ExtractPartitionAuto = true
			},
		},
		{
			name: "valid full numeric bounds discovery",
			mutate: func(c *IngestConfig) {
				c.IntervalStart = nil
				c.IntervalEnd = nil
				c.ExtractPartitionInterval = 0
				c.ExtractPartitionAuto = true
			},
		},
		{
			name:    "mixed interval modes rejected",
			mutate:  func(c *IngestConfig) { c.ExtractPartitionAuto = true },
			wantErr: "extract-partition-interval",
		},
		{
			name:    "missing column",
			mutate:  func(c *IngestConfig) { c.ExtractPartitionBy = "" },
			wantErr: "extract-partition-by",
		},
		{
			name:    "missing interval",
			mutate:  func(c *IngestConfig) { c.ExtractPartitionInterval = 0 },
			wantErr: "extract-partition-interval",
		},
		{
			name:    "missing interval start",
			mutate:  func(c *IngestConfig) { c.IncrementalKey = "updated_at"; c.IntervalStart = nil },
			wantErr: "interval-start",
		},
		{
			name:    "missing interval end",
			mutate:  func(c *IngestConfig) { c.IncrementalKey = "updated_at"; c.IntervalEnd = nil },
			wantErr: "interval-end",
		},
		{
			name:    "sql limit rejected",
			mutate:  func(c *IngestConfig) { c.SQLLimit = 10 },
			wantErr: "sql-limit",
		},
		{
			name:    "stream rejected",
			mutate:  func(c *IngestConfig) { c.Stream = true; c.IncrementalStrategy = "" },
			wantErr: "stream",
		},
		{
			name:    "cdc rejected",
			mutate:  func(c *IngestConfig) { c.SourceURI = "postgres+cdc://localhost/db" },
			wantErr: "source-uri",
		},
		{
			name:    "change tracking rejected",
			mutate:  func(c *IngestConfig) { c.SourceURI = "mssql+ct://localhost/db" },
			wantErr: "source-uri",
		},
		{
			name:   "custom query accepted",
			mutate: func(c *IngestConfig) { c.SourceTable = "query:select * from orders" },
		},
		{
			name:    "full refresh rejected",
			mutate:  func(c *IngestConfig) { c.FullRefresh = true },
			wantErr: "full-refresh",
		},
		{
			name:   "replace accepted",
			mutate: func(c *IngestConfig) { c.IncrementalStrategy = StrategyReplace },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SourceURI = "postgres://localhost/db"
			cfg.SourceTable = "public.orders"
			cfg.DestURI = "duckdb:///tmp/out.duckdb"
			cfg.IntervalStart = &start
			cfg.IntervalEnd = &end
			cfg.ExtractPartitionBy = "created_at"
			cfg.ExtractPartitionInterval = 7 * 24 * time.Hour
			cfg.IncrementalStrategy = StrategyMerge
			if tt.mutate != nil {
				tt.mutate(cfg)
			}

			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestIngestConfigValidate_ChangeTrackingRejectsExplicitReplace(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SourceURI = "mssql+ct://example:1433/app"
	cfg.SourceTable = "dbo.users"
	cfg.DestURI = "duckdb:///tmp/out.duckdb"
	cfg.IncrementalStrategy = StrategyReplace
	cfg.IncrementalStrategyExplicit = true

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if !strings.Contains(err.Error(), "incremental-strategy") {
		t.Fatalf("expected incremental-strategy validation error, got %v", err)
	}
}

func TestIngestConfigValidate_ChangeTrackingAllowsDefaultReplace(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SourceURI = "mssql+ct://example:1433/app"
	cfg.SourceTable = "dbo.users"
	cfg.DestURI = "duckdb:///tmp/out.duckdb"

	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestIngestConfigValidate_ChangeTrackingAllowsExplicitReplaceWithFullRefresh(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SourceURI = "mssql+ct://example:1433/app"
	cfg.SourceTable = "dbo.users"
	cfg.DestURI = "duckdb:///tmp/out.duckdb"
	cfg.IncrementalStrategy = StrategyReplace
	cfg.IncrementalStrategyExplicit = true
	cfg.FullRefresh = true

	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestIngestConfigValidate_SourceTables(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(c *IngestConfig)
		wantErr string
	}{
		{
			name:   "valid subset",
			mutate: func(c *IngestConfig) { c.SourceTables = []string{"users", "orders"} },
		},
		{
			name: "single table is unaffected",
			mutate: func(c *IngestConfig) {
				c.SourceTable = "users"
			},
		},
		{
			name: "cannot combine with a single table",
			mutate: func(c *IngestConfig) {
				c.SourceTable = "users"
				c.SourceTables = []string{"users", "orders"}
			},
			wantErr: "both a single table and a table list",
		},
		{
			name: "non-cdc source rejected",
			mutate: func(c *IngestConfig) {
				c.SourceURI = "postgres://localhost:5432/db"
				c.SourceTables = []string{"users", "orders"}
			},
			wantErr: "CDC sources only",
		},
		{
			name:    "single-entry list rejected",
			mutate:  func(c *IngestConfig) { c.SourceTables = []string{"users"} },
			wantErr: "at least two tables",
		},
		{
			name:    "blank entry rejected",
			mutate:  func(c *IngestConfig) { c.SourceTables = []string{"users", " "} },
			wantErr: "empty entry",
		},
		{
			name:    "duplicate entry rejected",
			mutate:  func(c *IngestConfig) { c.SourceTables = []string{"users", "users"} },
			wantErr: "repeats users",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SourceURI = "postgres+cdc://localhost:5432/db"
			cfg.DestURI = "duckdb://out.duckdb"
			tt.mutate(cfg)

			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestIngestConfigValidate_SubsetLeavesDestTableEmpty(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SourceURI = "postgres+cdc://localhost:5432/db"
	cfg.DestURI = "duckdb://out.duckdb"
	cfg.SourceTables = []string{"users", "orders"}

	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Multi-table runs derive each destination table from the source table, so
	// DestTable must not be defaulted to a joined name.
	if cfg.DestTable != "" {
		t.Fatalf("DestTable = %q, want empty", cfg.DestTable)
	}
}

func TestIngestConfigValidate_CDCNoSnapshot(t *testing.T) {
	for _, tt := range []struct {
		name    string
		change  func(*IngestConfig)
		wantErr string
	}{
		{name: "bootstrap", change: func(c *IngestConfig) { c.CDCStartLSN = "1/ABCDEF" }},
		{name: "resume", change: func(c *IngestConfig) {}},
		{name: "alias auto", change: func(c *IngestConfig) {
			c.SourceURI = "postgresql+cdc://localhost/db"
			c.CDCSnapshotMode = "auto"
		}},
		{name: "alias bootstrap", change: func(c *IngestConfig) {
			c.SourceURI = "postgresql+cdc://localhost/db?slot=external"
			c.CDCStartLSN = "1/ABCDEF"
		}},
		{name: "subset", change: func(c *IngestConfig) { c.SourceTable = ""; c.SourceTables = []string{"a", "b"} }},
		{name: "unknown mode", change: func(c *IngestConfig) { c.CDCSnapshotMode = "skip" }, wantErr: "must be auto or never"},
		{name: "wrong source", change: func(c *IngestConfig) { c.SourceURI = "mysql+cdc://localhost/db" }, wantErr: "only supported for postgres+cdc"},
		{name: "no selection", change: func(c *IngestConfig) { c.SourceTable = "" }, wantErr: "explicitly select tables"},
		{name: "no slot", change: func(c *IngestConfig) { c.SourceURI = "postgres+cdc://localhost/db" }, wantErr: "existing explicit slot"},
		{name: "full refresh", change: func(c *IngestConfig) { c.FullRefresh = true }, wantErr: "cannot be combined"},
		{name: "append", change: func(c *IngestConfig) { c.IncrementalStrategy = StrategyAppend }, wantErr: "requires merge"},
		{name: "explicit replace", change: func(c *IngestConfig) { c.IncrementalStrategyExplicit = true }, wantErr: "requires merge"},
		{name: "invalid LSN", change: func(c *IngestConfig) { c.CDCStartLSN = "now" }, wantErr: "nonzero PostgreSQL LSN"},
		{name: "zero LSN", change: func(c *IngestConfig) { c.CDCStartLSN = "0/0" }, wantErr: "nonzero PostgreSQL LSN"},
		{name: "LSN without never", change: func(c *IngestConfig) { c.CDCSnapshotMode = "auto"; c.CDCStartLSN = "0/1234" }, wantErr: "requires --cdc-snapshot-mode never"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SourceURI = "postgres+cdc://localhost/db?slot=external"
			cfg.DestURI = "postgres://localhost/dest"
			cfg.SourceTable = "public.orders"
			cfg.CDCSnapshotMode = "never"
			tt.change(cfg)
			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestIngestConfigValidateCDCChunkedSnapshot(t *testing.T) {
	for _, tt := range []struct {
		name    string
		change  func(*IngestConfig)
		wantErr string
	}{
		{name: "inmemory", change: func(c *IngestConfig) {}},
		{name: "destination", change: func(c *IngestConfig) { c.CDCSnapshotExecution, c.CDCWALStaging = "parallel", "destination" }},
		{name: "parallel", change: func(c *IngestConfig) { c.CDCSnapshotExecution = "parallel" }},
		{name: "serial destination", change: func(c *IngestConfig) { c.CDCSnapshotExecution = "serial"; c.CDCWALStaging = "destination" }, wantErr: "destination staging requires --cdc-snapshot-execution parallel"},
		{name: "disabled serial destination", change: func(c *IngestConfig) {
			c.CDCChunkedSnapshot, c.CDCSnapshotExecution, c.CDCWALStaging = false, "serial", "destination"
		}},
		{name: "unknown execution", change: func(c *IngestConfig) { c.CDCSnapshotExecution = "concurrent" }, wantErr: "cdc-snapshot-execution must be parallel or serial"},
		{name: "unknown execution while disabled", change: func(c *IngestConfig) { c.CDCChunkedSnapshot = false; c.CDCSnapshotExecution = "concurrent" }, wantErr: "cdc-snapshot-execution must be parallel or serial"},
		{name: "alias", change: func(c *IngestConfig) { c.SourceURI = "postgresql+cdc://localhost/db" }},
		{name: "multi table", change: func(c *IngestConfig) { c.SourceTable = ""; c.SourceTables = []string{"public.a", "public.b"} }},
		{name: "wrong source", change: func(c *IngestConfig) { c.SourceURI = "mysql+cdc://localhost/db" }, wantErr: "only supported for postgres+cdc"},
		{name: "regular postgres", change: func(c *IngestConfig) { c.SourceURI = "postgres://localhost/db" }, wantErr: "only supported for postgres+cdc"},
		{name: "never", change: func(c *IngestConfig) { c.CDCSnapshotMode = "never" }, wantErr: "cannot be combined with CDC snapshot mode never"},
		{name: "external baseline", change: func(c *IngestConfig) { c.CDCStartLSN = "1/ABCDEF" }, wantErr: "cannot be combined with --cdc-start-lsn"},
		{name: "negative chunk size", change: func(c *IngestConfig) { c.CDCSnapshotChunkSize = -1 }, wantErr: "cdc-snapshot-chunk-size"},
		{name: "negative timeout", change: func(c *IngestConfig) { c.CDCSnapshotChunkTimeout = -time.Second }, wantErr: "cdc-snapshot-chunk-timeout"},
		{name: "negative buffer", change: func(c *IngestConfig) { c.CDCWALBufferBytes = -1 }, wantErr: "cdc-wal-buffer-bytes"},
		{name: "negative finite flush interval", change: func(c *IngestConfig) { c.FlushInterval = -time.Second }, wantErr: "flush-interval"},
		{name: "negative finite flush records", change: func(c *IngestConfig) { c.FlushRecords = -1 }, wantErr: "flush-records"},
		{name: "explicit replace", change: func(c *IngestConfig) { c.IncrementalStrategyExplicit = true }, wantErr: "require merge"},
		{name: "append", change: func(c *IngestConfig) { c.IncrementalStrategy = StrategyAppend }, wantErr: "require merge"},
		{name: "scd2", change: func(c *IngestConfig) { c.IncrementalStrategy = StrategySCD2 }, wantErr: "require merge"},
		{name: "delete insert", change: func(c *IngestConfig) { c.IncrementalStrategy = StrategyDeleteInsert }, wantErr: "require merge"},
		{name: "limit", change: func(c *IngestConfig) { c.SQLLimit = 1 }, wantErr: "sql-limit"},
		{name: "exclude columns", change: func(c *IngestConfig) { c.SQLExcludeColumns = []string{"payload"} }, wantErr: "sql-exclude-columns"},
		{name: "incremental key", change: func(c *IngestConfig) { c.IncrementalKey = "id" }, wantErr: "incremental-key"},
		{name: "predicate", change: func(c *IngestConfig) { c.IncrementalPredicate = "id > 5" }, wantErr: "incremental-predicate"},
		{name: "interval start", change: func(c *IngestConfig) { now := time.Now(); c.IntervalStart = &now }, wantErr: "interval-start"},
		{name: "interval end", change: func(c *IngestConfig) { now := time.Now(); c.IntervalEnd = &now }, wantErr: "interval-end"},
		{name: "partition", change: func(c *IngestConfig) { c.ExtractPartitionBy = "id" }, wantErr: "extract-partition-by"},
		{name: "unknown staging", change: func(c *IngestConfig) { c.CDCWALStaging = "invalid" }, wantErr: "must be memory, inmemory, destination, or disk"},
		{name: "unknown staging while disabled", change: func(c *IngestConfig) { c.CDCChunkedSnapshot = false; c.CDCWALStaging = "invalid" }, wantErr: "must be memory, inmemory, destination, or disk"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SourceURI = "postgres+cdc://localhost/db"
			cfg.DestURI = "postgres://localhost/dest"
			cfg.SourceTable = "public.orders"
			cfg.CDCChunkedSnapshot = true
			tt.change(cfg)
			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestCDCChunkedSnapshotProgrammaticDefaults(t *testing.T) {
	cfg := &IngestConfig{
		SourceURI:          "postgres+cdc://localhost/db",
		DestURI:            "postgres://localhost/dest",
		SourceTable:        "public.orders",
		CDCChunkedSnapshot: true,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.CDCSnapshotExecution != "serial" {
		t.Fatalf("chunked snapshot execution = %q, want serial", cfg.CDCSnapshotExecution)
	}
	if cfg.CDCSnapshotChunkSize != DefaultCDCSnapshotChunkSize ||
		cfg.CDCSnapshotChunkTimeout != DefaultCDCSnapshotChunkTimeout ||
		cfg.CDCWALBufferBytes != DefaultCDCWALBufferBytes || cfg.CDCWALStaging != "inmemory" {
		t.Fatalf("chunked snapshot defaults = (%d, %s, %d, %q)", cfg.CDCSnapshotChunkSize, cfg.CDCSnapshotChunkTimeout, cfg.CDCWALBufferBytes, cfg.CDCWALStaging)
	}
	if cfg.FlushInterval != 30*time.Second || cfg.FlushRecords != 50000 {
		t.Fatalf("chunked snapshot flush defaults = (%s, %d)", cfg.FlushInterval, cfg.FlushRecords)
	}

	cfg.CDCSnapshotMode = "never"
	if err := cfg.ValidateCDCSnapshotMode(); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("inherited never policy validation = %v", err)
	}
}

func TestCDCChunkedSnapshotDisabledByDefault(t *testing.T) {
	if DefaultConfig().CDCChunkedSnapshot {
		t.Fatal("chunked snapshots must be opt in")
	}
	if DefaultConfig().CDCSnapshotExecution != "serial" {
		t.Fatal("chunked snapshot execution must default to serial")
	}
	cfg := &IngestConfig{}
	cfg.ApplyCDCChunkedSnapshotDefaults()
	if cfg.CDCSnapshotExecution != "" || cfg.CDCSnapshotChunkSize != 0 || cfg.CDCSnapshotChunkTimeout != 0 || cfg.CDCWALBufferBytes != 0 || cfg.CDCWALStaging != "" {
		t.Fatal("chunked snapshot defaults changed a disabled configuration")
	}
}

func TestIngestConfigValidateRefreshID(t *testing.T) {
	for _, tc := range []struct {
		name                string
		stream, fullRefresh bool
		wantError           bool
	}{
		{"durable streaming refresh", true, true, false},
		{"missing refresh", true, false, true},
		{"missing streaming", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.SourceURI = "postgres+cdc://localhost/db"
			cfg.DestURI = "postgres://localhost/dest"
			cfg.IncrementalStrategy = StrategyMerge
			cfg.Stream = tc.stream
			cfg.FullRefresh = tc.fullRefresh
			cfg.RefreshID = "stream:opaque-request"
			err := cfg.Validate()
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "refresh-id") {
					t.Fatalf("expected refresh-id validation, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestChangeTrackingStreamingRefreshRequiresMerge(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SourceURI = "mssql+ct://source/db"
	cfg.SourceTable = "dbo.users"
	cfg.DestURI = "postgres://destination/db"
	cfg.Stream, cfg.FullRefresh = true, true
	cfg.IncrementalStrategy, cfg.IncrementalStrategyExplicit = StrategyAppend, true
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "incremental-strategy") {
		t.Fatalf("expected CT streaming strategy rejection, got %v", err)
	}
	cfg.IncrementalStrategy = StrategyMerge
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.Stream = false
	cfg.IncrementalStrategy = StrategyReplace
	if err := cfg.Validate(); err != nil {
		t.Fatalf("batch refresh should still allow replace: %v", err)
	}
}

func TestEffectivePageSize(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DestURI = "oracle://u:p@h:1521/svc"
	if got := cfg.EffectivePageSize(); got != defaultOraclePageSize {
		t.Fatalf("oracle default page size = %d", got)
	}
	cfg.DestURI = "exadata://u:p@h:1521/svc"
	if got := cfg.EffectivePageSize(); got != defaultOraclePageSize {
		t.Fatalf("exadata default page size = %d", got)
	}
	cfg.PageSize = 1234
	if got := cfg.EffectivePageSize(); got != 1234 {
		t.Fatalf("explicit page size = %d", got)
	}
	cfg.PageSize = DefaultPageSize
	cfg.PageSizeExplicit = true
	if got := cfg.EffectivePageSize(); got != DefaultPageSize {
		t.Fatalf("explicit default page size = %d", got)
	}
	cfg.PageSizeExplicit = false
	cfg.PageSize = DefaultPageSize
	cfg.DestURI = "postgres://h/db"
	if got := cfg.EffectivePageSize(); got != DefaultPageSize {
		t.Fatalf("postgres page size = %d", got)
	}
}
