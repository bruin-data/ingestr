package cloudflare

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
)

//go:generate go run ./internal/gencatalog -out catalog.json -docs ../../../docs/supported-sources/cloudflare-tables.md

//go:embed catalog.json
var catalogJSON []byte

const (
	formatJSON   = "json"
	formatSCIM   = "scim"
	formatNDJSON = "ndjson"
	formatCSV    = "csv"
	formatText   = "text"
	formatBinary = "binary"

	timeRFC3339 = "rfc3339"
	timeDate    = "date"
	timeUnix    = "unix"
	timeUnixMS  = "unix_ms"
)

type paging struct {
	Page       string `json:"page,omitempty"`
	Size       string `json:"size,omitempty"`
	MaxSize    int    `json:"max_size,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	Offset     string `json:"offset,omitempty"`
	StartIndex bool   `json:"start_index,omitempty"`
}

type timeFilter struct {
	Start    string `json:"start,omitempty"`
	End      string `json:"end,omitempty"`
	Format   string `json:"format"`
	Required bool   `json:"required,omitempty"`
}

type pathParam struct {
	Name   string   `json:"name"`
	Parent string   `json:"parent,omitempty"`
	Field  string   `json:"field,omitempty"`
	Enum   []string `json:"enum,omitempty"`
}

type endpoint struct {
	Name           string      `json:"name"`
	Path           string      `json:"path"`
	Summary        string      `json:"summary,omitempty"`
	Format         string      `json:"format"`
	ResultPath     string      `json:"result_path,omitempty"`
	List           bool        `json:"list,omitempty"`
	Paging         *paging     `json:"paging,omitempty"`
	Time           *timeFilter `json:"time,omitempty"`
	PrimaryKey     []string    `json:"pk,omitempty"`
	IncrementalKey string      `json:"incremental_key,omitempty"`
	Params         []pathParam `json:"params,omitempty"`
	Query          []string    `json:"query,omitempty"`
	Required       []string    `json:"required,omitempty"`
	Deprecated     bool        `json:"deprecated,omitempty"`
}

type endpointCatalog struct {
	byName map[string]*endpoint
	byPath map[string]*endpoint
	names  []string
}

var (
	catalogOnce   sync.Once
	catalogLoaded *endpointCatalog
	catalogErr    error
)

func loadCatalog() (*endpointCatalog, error) {
	catalogOnce.Do(func() {
		var list []*endpoint
		if err := json.Unmarshal(catalogJSON, &list); err != nil {
			catalogErr = fmt.Errorf("failed to decode embedded Cloudflare endpoint catalog: %w", err)
			return
		}
		c := &endpointCatalog{
			byName: make(map[string]*endpoint, len(list)),
			byPath: make(map[string]*endpoint, len(list)),
		}
		for _, ep := range list {
			c.byName[ep.Name] = ep
			c.byPath[ep.Path] = ep
			c.names = append(c.names, ep.Name)
		}
		sort.Strings(c.names)
		catalogLoaded = c
	})
	return catalogLoaded, catalogErr
}

func (e *endpoint) acceptsQuery(name string) bool {
	for _, q := range e.Query {
		if q == name {
			return true
		}
	}
	return false
}

func (e *endpoint) hasParam(name string) bool {
	for _, p := range e.Params {
		if p.Name == name {
			return true
		}
	}
	return false
}
