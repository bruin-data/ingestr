package omnigraph

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterDestination(
		[]string{"omnigraph"},
		func() interface{} { return New() },
	)
}
