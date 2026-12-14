package concur

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"concur", "sapconcur"},
		func() interface{} { return NewConcurSource() },
	)
}
