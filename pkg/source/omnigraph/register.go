package omnigraph

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"omnigraph"},
		func() interface{} { return New() },
	)
}
