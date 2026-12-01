package gong

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"gong"},
		func() interface{} { return NewGongSource() },
	)
}
