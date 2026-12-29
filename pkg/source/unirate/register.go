package unirate

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"unirate"},
		func() interface{} { return New() },
	)
}
