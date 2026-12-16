package confluence

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"confluence"},
		func() interface{} { return NewConfluenceSource() },
	)
}
