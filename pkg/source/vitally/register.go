package vitally

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"vitally"},
		func() interface{} { return NewVitallySource() },
	)
}
