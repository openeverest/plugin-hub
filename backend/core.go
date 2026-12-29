// Where OpenEverest core is.
//
// Core publishes nothing for extensions to discover: like any client, an
// extension is told where core is when it is installed. The OpenEverest
// extension contract (openeverest/openeverest, api/contract) names the
// settings every extension reads:
//
//   - OPENEVEREST_URL (chart value openeverest.url): the base URL of core's
//     API server, scheme included.
//   - OPENEVEREST_NAMESPACE (chart value openeverest.namespace): the
//     namespace core runs in.
//
// When OPENEVEREST_NAMESPACE is unset, core's namespace is this pod's own,
// which it is when plugin-hub is bundled in the core chart. When
// OPENEVEREST_URL is unset, the URL is core's default Service in that
// namespace.
package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/openeverest/openeverest/api/v2/contract"
)

const (
	openeverestURLEnv       = contract.URLEnv
	openeverestNamespaceEnv = contract.NamespaceEnv
	// podNamespaceEnv is this pod's namespace, from the downward API.
	podNamespaceEnv = "POD_NAMESPACE"

	// Core's API server Service and port in the core chart's defaults.
	defaultCoreService = "openeverest-server"
	defaultCorePort    = "8080"

	// urlSetting names the setting to change in error messages.
	urlSetting = "openeverest.url (" + openeverestURLEnv + ")"
)

// errNoCoreURL is returned when neither a URL nor a namespace to build the
// default one from is configured.
var errNoCoreURL = errors.New("the OpenEverest URL is not configured: set " + urlSetting +
	", or " + podNamespaceEnv + " to the namespace core runs in")

// coreNamespace is the namespace OpenEverest core runs in:
// OPENEVEREST_NAMESPACE, else this pod's namespace.
func coreNamespace() string {
	if v := strings.TrimSpace(os.Getenv(openeverestNamespaceEnv)); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv(podNamespaceEnv))
}

// openeverestURL is the base URL of core's API server, without a trailing
// slash: OPENEVEREST_URL, else
// http://openeverest-server.<core namespace>.svc:8080. It is "" only when no
// namespace is known either.
//
// The Service's DNS name, not the OPENEVEREST_SERVER_SERVICE_HOST-style variables
// Kubernetes injects: those are a snapshot of the ClusterIP taken when this
// pod started, and go stale when the Service is recreated. The chart turns
// them off (enableServiceLinks: false).
func openeverestURL() string {
	if url := strings.TrimSpace(os.Getenv(openeverestURLEnv)); url != "" {
		return strings.TrimRight(url, "/")
	}
	ns := coreNamespace()
	if ns == "" {
		return ""
	}
	return "http://" + defaultCoreService + "." + ns + ".svc:" + defaultCorePort
}

// coreRequestError explains a failed request to core at base, naming the
// setting that points plugin-hub at core.
func coreRequestError(base string, err error) error {
	var (
		verify    *tls.CertificateVerificationError
		unknownCA x509.UnknownAuthorityError
		hostname  x509.HostnameError
	)
	if errors.As(err, &verify) || errors.As(err, &unknownCA) || errors.As(err, &hostname) {
		return fmt.Errorf("OpenEverest at %s: %w; plugin-hub trusts only the system's certificate "+
			"authorities, so with TLS on core's server set %s to a URL with a publicly trusted "+
			"certificate, such as the Ingress hostname", base, err, urlSetting)
	}
	return fmt.Errorf("could not reach OpenEverest at %s (set %s if core is elsewhere): %w", base, urlSetting, err)
}
