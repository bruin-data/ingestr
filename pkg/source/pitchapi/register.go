package pitchapi

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"pitchapi"},
		func() interface{} { return NewPitchAPISource() },
	)
}
