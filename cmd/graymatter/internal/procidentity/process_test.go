package procidentity

import "testing"

func TestProcessIdentityTokenIncludesBoot(t *testing.T) {
	if bootStartToken("boot-a", 42) == bootStartToken("boot-b", 42) {
		t.Fatal("process identity token ignores the Linux boot ID")
	}
}
