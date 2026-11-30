//go:build !osde2e

package osde2etests

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// This suite covers the taint failure diagnostics only. It is excluded from the osde2e
// build so the e2e suite binary keeps exactly the specs it has today, and it needs no
// API server, cluster, or OCM credentials of any kind.
func TestTaintDiagnostics(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Taint Diagnostics Suite")
}
