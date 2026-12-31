// Package shimtest adapts pre-contraction transport probes. Never link it
// into the daemon. Remove with the raw transport tests in #328–#330.
package shimtest

import (
	"context"
	"testing"

	"github.com/ningw42/copilotd/internal/endpoint"
	"github.com/ningw42/copilotd/internal/shim/internal/binding"
)

func init() {
	if !testing.Testing() {
		panic("shimtest is only for transport tests")
	}
}

func HTTP(name string, newProbe func(context.Context) any, endpoints ...endpoint.HTTPForward) binding.Registration {
	http := make(map[endpoint.HTTPForward]binding.Factory[any])
	for _, ep := range endpoints {
		http[ep] = newProbe
	}
	return binding.Bridge(binding.Registration{Name: name, Enabled: true}, http, nil)
}

func WS(name string, newProbe func(context.Context) any) binding.Registration {
	return binding.Bridge(binding.Registration{Name: name, Enabled: true}, nil, newProbe)
}
