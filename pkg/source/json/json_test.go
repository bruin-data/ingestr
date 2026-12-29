package json

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestJSONByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	rows := make([]map[string]interface{}, 0, 50)
	for i := 0; i < 50; i++ {
		rows = append(rows, map[string]interface{}{"id": i, "name": wide})
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	fp := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(fp, data, 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(max int64) (int64, int64) {
		s := &JSONSource{filePath: fp}
		results, err := s.read(context.Background(), source.ReadOptions{MaxBatchBytes: max})
		if err != nil {
			t.Fatal(err)
		}
		var b, rw int64
		for res := range results {
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			b++
			rw += res.Batch.NumRows()
			res.Batch.Release()
		}
		return b, rw
	}

	offB, offR := run(0)
	onB, onR := run(4096)
	if offB != 1 {
		t.Fatalf("cap-off batches=%d want 1", offB)
	}
	if onB <= 1 {
		t.Fatalf("cap-on batches=%d want >1", onB)
	}
	if offR != onR || offR != 50 {
		t.Fatalf("row mismatch off=%d on=%d", offR, onR)
	}
}

func TestJSONReadPreservesLargeIntegers(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(fp, []byte(`[{"id":1234567890123456789},{"id":9007199254740993}]`), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &JSONSource{filePath: fp}
	results, err := s.read(context.Background(), source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}

	var values []string
	for res := range results {
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		column := res.Batch.Column(0)
		unknown, ok := column.(*schema.UnknownArray)
		if !ok {
			t.Fatalf("expected unknown column, got %T (%s)", column, column.DataType())
		}
		storage, ok := unknown.Storage().(*array.String)
		if !ok {
			t.Fatalf("expected string storage, got %T", unknown.Storage())
		}
		for i := 0; i < storage.Len(); i++ {
			values = append(values, storage.Value(i))
		}
		res.Batch.Release()
	}
	if len(values) != 2 || values[0] != "1234567890123456789" || values[1] != "9007199254740993" {
		t.Fatalf("values=%v, want [1234567890123456789 9007199254740993]", values)
	}
}
