package outreach

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"outreach"},
		func() interface{} { return NewOutreachSource() },
	)
}
