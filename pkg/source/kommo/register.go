package kommo

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"kommo"},
		func() interface{} { return NewKommoSource() },
	)
}
