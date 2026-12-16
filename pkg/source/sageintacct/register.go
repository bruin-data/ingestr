package sageintacct

import "github.com/bruin-data/ingestr/internal/registry"

func init() {
	registry.RegisterSource(
		[]string{"sageintacct"},
		func() interface{} { return NewSageIntacctSource() },
	)
}
