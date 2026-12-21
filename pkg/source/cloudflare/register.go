package cloudflare

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"cloudflare"},
		func() interface{} { return NewCloudflareSource() },
	)
}
