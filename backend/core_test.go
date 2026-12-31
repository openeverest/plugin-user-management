package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func envOf(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

func TestLocateCore(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want coreLocation
	}{
		{
			name: "both variables set",
			env: map[string]string{
				"OPENEVEREST_URL":       "https://openeverest.example.com/",
				"OPENEVEREST_NAMESPACE": "everest-system",
				"POD_NAMESPACE":         "plugins",
			},
			want: coreLocation{
				URL: "https://openeverest.example.com", URLFrom: "OPENEVEREST_URL",
				Namespace: "everest-system", NamespaceFrom: "OPENEVEREST_NAMESPACE",
			},
		},
		{
			name: "no URL: core's default Service in OPENEVEREST_NAMESPACE",
			env: map[string]string{
				"OPENEVEREST_NAMESPACE": "everest-system",
				"POD_NAMESPACE":         "plugins",
			},
			want: coreLocation{
				URL:       "http://openeverest-server.everest-system.svc:8080",
				Namespace: "everest-system", NamespaceFrom: "OPENEVEREST_NAMESPACE",
			},
		},
		{
			name: "no namespace: core runs beside the plugin",
			env: map[string]string{
				"OPENEVEREST_URL": "http://core:8080",
				"POD_NAMESPACE":   "openeverest-system",
			},
			want: coreLocation{
				URL: "http://core:8080", URLFrom: "OPENEVEREST_URL",
				Namespace: "openeverest-system", NamespaceFrom: "POD_NAMESPACE",
			},
		},
		{
			name: "neither variable: the default Service in the pod's namespace",
			env:  map[string]string{"POD_NAMESPACE": "openeverest-system"},
			want: coreLocation{
				URL:       "http://openeverest-server.openeverest-system.svc:8080",
				Namespace: "openeverest-system", NamespaceFrom: "POD_NAMESPACE",
			},
		},
		{
			name: "blank values are unset",
			env: map[string]string{
				"OPENEVEREST_URL":       "  ",
				"OPENEVEREST_NAMESPACE": " ",
				"POD_NAMESPACE":         " openeverest-system ",
			},
			want: coreLocation{
				URL:       "http://openeverest-server.openeverest-system.svc:8080",
				Namespace: "openeverest-system", NamespaceFrom: "POD_NAMESPACE",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := locateCore(envOf(tc.env))
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestLocateCoreNoNamespace(t *testing.T) {
	// A URL alone is not enough: the namespace is part of the contract.
	for _, env := range []map[string]string{{}, {"OPENEVEREST_URL": "http://core:8080"}} {
		_, err := locateCore(envOf(env))
		require.Error(t, err)
		for _, name := range []string{"OPENEVEREST_NAMESPACE", "openeverest.namespace", "POD_NAMESPACE"} {
			assert.Contains(t, err.Error(), name)
		}
	}
}

func TestLocateCoreBadURL(t *testing.T) {
	for _, raw := range []string{"openeverest-server:8080", "ftp://core", "http://", "http://core/?a=b", "http://core/#x"} {
		_, err := locateCore(envOf(map[string]string{"OPENEVEREST_URL": raw, "POD_NAMESPACE": "ns"}))
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), "openeverest.url", raw)
	}
}

func TestURLHint(t *testing.T) {
	def, err := locateCore(envOf(map[string]string{"POD_NAMESPACE": "openeverest-system"}))
	require.NoError(t, err)
	assert.Contains(t, def.urlHint(), "the default for OpenEverest in namespace openeverest-system (from POD_NAMESPACE)")
	assert.Contains(t, def.urlHint(), "openeverest.url")

	set, err := locateCore(envOf(map[string]string{"OPENEVEREST_URL": "http://core:8080", "POD_NAMESPACE": "ns"}))
	require.NoError(t, err)
	assert.Contains(t, set.urlHint(), "http://core:8080 (from OPENEVEREST_URL)")
}

func TestUserToken(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{
			name:    "delegated user token from core's plugin proxy",
			headers: map[string]string{"OpenEverest-Delegated-Token": "delegated"},
			want:    "delegated",
		},
		{
			name: "the delegated token wins",
			headers: map[string]string{
				"OpenEverest-Delegated-Token": "delegated",
				"Authorization":               "Bearer direct",
			},
			want: "delegated",
		},
		{
			name:    "a direct request's bearer token",
			headers: map[string]string{"Authorization": "Bearer direct"},
			want:    "direct",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/users", nil)
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			got, err := userToken(r)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	for _, auth := range []string{"", "Bearer ", "Basic abc"} {
		r := httptest.NewRequest(http.MethodGet, "/api/users", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		_, err := userToken(r)
		var se *statusError
		require.ErrorAs(t, err, &se, auth)
		assert.Equal(t, http.StatusUnauthorized, se.status)
	}
}
