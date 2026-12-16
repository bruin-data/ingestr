package elevenx

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"11x"},
		func() interface{} { return NewElevenXSource() },
	)
}
