package iggy

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"iggy"},
		func() interface{} { return &Source{} },
	)
}
