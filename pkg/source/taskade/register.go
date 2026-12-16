package taskade

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"taskade"},
		func() interface{} { return NewTaskadeSource() },
	)
}
