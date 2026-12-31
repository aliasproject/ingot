package commands

import (
	"strings"
	"testing"
)

func TestDoctorResolverWarnsWhenEveryLookupGoesToIngot(t *testing.T) {
	oldStatus, oldAll := testDomainResolverStatus, resolverSendsAllLookups
	t.Cleanup(func() { testDomainResolverStatus, resolverSendsAllLookups = oldStatus, oldAll })
	testDomainResolverStatus = func() (bool, string) { return true, "/etc/example" }

	for _, all := range []bool{true, false} {
		resolverSendsAllLookups = func() bool { return all }
		r := &doctorReport{quiet: true}
		doctorResolver(r)
		if r.passed != 1 || r.failed != 0 {
			t.Errorf("all=%v: %d passed, %d failed; want 1, 0", all, r.passed, r.failed)
		}
		warned := false
		for _, c := range r.checks {
			if c.Status == "warn" && strings.Contains(c.Message, "Every DNS lookup") && c.Fix == "ingot dns-setup" {
				warned = true
			}
		}
		if warned != all {
			t.Errorf("all=%v: warned = %v", all, warned)
		}
	}
}
