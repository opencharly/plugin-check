package check

import (
	"os"
	"testing"
)

// TestCaCertificatesRehashBundleAllowance pins the exemption for update-ca-certificates'
// rehash warning about its own bundle file: the entry claims exactly that sentence, and a
// rehash warning about any other file stays counted.
func TestCaCertificatesRehashBundleAllowance(t *testing.T) {
	line := `rehash: warning: skipping ca-certificates.crt, it does not contain exactly one certificate or CRL`
	sev, _, ok := classifyDiagnosticLine(line)
	if !ok {
		t.Fatalf("%q was not recognised as a diagnostic at all", line)
	}
	if sev != severityWarning {
		t.Fatalf("%q: want the warning tier, got %v", line, sev)
	}
	if a := allowanceFor(sev, line); a == nil || a.ID != "ca-certificates-rehash-bundle" {
		t.Fatalf("%q: want the ca-certificates-rehash-bundle allowance, got %v", line, a)
	}
	other := `rehash: warning: skipping my-corp-chain.pem, it does not contain exactly one certificate or CRL`
	if sev, _, ok := classifyDiagnosticLine(other); ok {
		if got := allowanceFor(sev, other); got != nil && got.ID == "ca-certificates-rehash-bundle" {
			t.Errorf("%q must NOT be claimed by the bundle entry", other)
		}
	}
}

// TestCaCertificatesRehashRetainedExcerpt proves the entry matches the byte-for-byte lines a real
// Ubuntu 26.04 runner bed emitted (check-githubrunner-ubuntu-vm deploy-add): with the entry the
// excerpt carries zero un-allowlisted warnings.
func TestCaCertificatesRehashRetainedExcerpt(t *testing.T) {
	b, err := os.ReadFile("testdata/ca-certificates-rehash/deploy-add-excerpt.log")
	if err != nil {
		t.Fatal(err)
	}
	d := scanStepDiagnostics(string(b))
	if d.Warnings != 0 || d.Allowlisted != 1 {
		t.Fatalf("excerpt: warnings=%d allowlisted=%d, want 0 and 1", d.Warnings, d.Allowlisted)
	}
}
