package main

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

// Providers renamed under openeverest/openeverest#4189 are served under the
// name their released versions register and the new one, by one engine.
func TestNewEnginesServesRenamedProvidersUnderBothNames(t *testing.T) {
	engines := newEngines(kubefake.NewClientset(), dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()))
	for legacy, current := range map[string]string{
		"provider-cloudnative-pg":     "cloudnative-pg",
		"provider-percona-postgresql": "percona-postgresql",
		"provider-kserve":             "kserve",
		"provider-seaweedfs":          "seaweedfs",
	} {
		e, ok := engines[current]
		if !ok {
			t.Fatalf("no engine for %q", current)
		}
		if engines[legacy] != e {
			t.Fatalf("engine for %q is not the engine for %q", legacy, current)
		}
	}
}
