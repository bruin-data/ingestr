package avalara

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"avalara"},
		func() interface{} { return NewAvalaraSource() },
	)
}
