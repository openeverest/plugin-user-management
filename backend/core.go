// Where OpenEverest core is, and who the caller is.
//
// Core publishes nothing for its extensions to discover: whoever installs a
// plugin tells it where core is. The OpenEverest extension contract
// (openeverest/openeverest, api/contract/ENVIRONMENT.md) names the settings
// every plugin reads:
//
//   - OPENEVEREST_URL (chart value openeverest.url): the base URL of core's
//     API server, scheme included.
//   - OPENEVEREST_NAMESPACE (chart value openeverest.namespace): the
//     namespace core runs in.
//
// When OPENEVEREST_NAMESPACE is unset, core is assumed to run beside the
// plugin, in its own namespace (POD_NAMESPACE, which the chart sets from the
// downward API). When OPENEVEREST_URL is unset, the URL is core's default
// Service in that namespace, http://openeverest-server.<namespace>.svc:8080.
//
// locateCore is the same logic as contract.LocateCore in
// github.com/openeverest/openeverest/api/v2; switch to it once that module is
// released.
package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const (
	// openeverestURLEnv and openeverestNamespaceEnv are the contract's
	// variables; the chart sets them from openeverest.url and
	// openeverest.namespace.
	openeverestURLEnv       = "OPENEVEREST_URL"
	openeverestNamespaceEnv = "OPENEVEREST_NAMESPACE"
	// podNamespaceEnv is the namespace this pod runs in, from the downward
	// API.
	podNamespaceEnv = "POD_NAMESPACE"

	openeverestURLValue       = "openeverest.url"
	openeverestNamespaceValue = "openeverest.namespace"

	// The name and port of the API server's Service when the core chart's
	// values leave them alone and server TLS is off.
	defaultCoreService = "openeverest-server"
	defaultCorePort    = 8080

	// delegatedTokenHeader carries, on every request core's plugin proxy
	// forwards for a signed-in user, the delegated user token core mints
	// for that request. Call the OpenEverest API with it, as a bearer token,
	// to act for the user. The proxy drops any value the caller sent.
	delegatedTokenHeader = "OpenEverest-Delegated-Token"
)

// coreLocation is where the plugin finds core, and where each part of it
// came from, so that errors can say what to set.
type coreLocation struct {
	// URL is the API server's base URL, scheme included, with no trailing
	// slash.
	URL string
	// URLFrom is openeverestURLEnv when that variable set URL, or empty when
	// URL is the default for Namespace.
	URLFrom string
	// Namespace is the namespace core runs in.
	Namespace string
	// NamespaceFrom is the variable that set Namespace.
	NamespaceFrom string
}

// locateCore works out where core is from the environment getenv, such as
// os.Getenv, reads: the namespace is OPENEVEREST_NAMESPACE, else
// POD_NAMESPACE; the URL is OPENEVEREST_URL, else core's default Service in
// that namespace. Values are trimmed, and an empty value is unset. It never
// reads service-link variables and never assumes a namespace.
func locateCore(getenv func(string) string) (coreLocation, error) {
	var loc coreLocation
	for _, env := range []string{openeverestNamespaceEnv, podNamespaceEnv} {
		if ns := strings.TrimSpace(getenv(env)); ns != "" {
			loc.Namespace, loc.NamespaceFrom = ns, env
			break
		}
	}
	if loc.Namespace == "" {
		return coreLocation{}, fmt.Errorf("the namespace OpenEverest runs in is unknown: set %s (Helm value %s), or %s to the namespace this plugin runs in when OpenEverest runs there too",
			openeverestNamespaceEnv, openeverestNamespaceValue, podNamespaceEnv)
	}

	raw := strings.TrimSpace(getenv(openeverestURLEnv))
	if raw == "" {
		loc.URL = fmt.Sprintf("http://%s.%s.svc:%d", defaultCoreService, loc.Namespace, defaultCorePort)
		return loc, nil
	}
	if err := checkURL(raw); err != nil {
		return coreLocation{}, fmt.Errorf("%s %q (Helm value %s): %w", openeverestURLEnv, raw, openeverestURLValue, err)
	}
	loc.URL, loc.URLFrom = strings.TrimRight(raw, "/"), openeverestURLEnv
	return loc, nil
}

// checkURL accepts an absolute http or https URL with a host and no query or
// fragment.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("not a URL")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return errors.New("must start with http:// or https://")
	case u.Host == "":
		return errors.New("has no host")
	case u.RawQuery != "" || u.Fragment != "":
		return errors.New("must not have a query or a fragment")
	}
	return nil
}

// urlHint is the sentence to add to an error reaching the API server: where
// the plugin looked, and what to set.
func (l coreLocation) urlHint() string {
	if l.URLFrom == "" {
		return fmt.Sprintf("OpenEverest's API server was expected at %s, the default for OpenEverest in namespace %s (from %s); if it runs elsewhere, or serves TLS, set %s (Helm value %s) to its URL",
			l.URL, l.Namespace, l.NamespaceFrom, openeverestURLEnv, openeverestURLValue)
	}
	return fmt.Sprintf("OpenEverest's API server was expected at %s (from %s); check %s (Helm value %s)",
		l.URL, l.URLFrom, openeverestURLEnv, openeverestURLValue)
}

// userToken returns the token to call the OpenEverest API with on behalf of
// the signed-in user: the delegated user token core's plugin proxy forwards,
// or, for a request that did not come through the proxy (such as one through
// a port-forward during development), its own bearer token. The proxy never
// forwards the caller's Authorization header.
func userToken(r *http.Request) (string, error) {
	if v := strings.TrimSpace(r.Header.Get(delegatedTokenHeader)); v != "" {
		return v, nil
	}
	if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		if v = strings.TrimSpace(v); v != "" {
			return v, nil
		}
	}
	return "", &statusError{status: http.StatusUnauthorized, message: "missing auth token"}
}
