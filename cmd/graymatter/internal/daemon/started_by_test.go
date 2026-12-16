package daemon

import (
	"os"
	"slices"
	"testing"
)

func TestDaemonArgsPassOnlyProjectID(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		input string
		want  string
	}{
		{"", ProjectID(wd)},
		{"captured-project", "captured-project"},
		{"/private/checkout/My Project_2/", "my-project-2"},
		{"/other/location/My Project_2/", "my-project-2"},
		{`Q:\private\checkout\My Project_2`, "my-project-2"},
		{`\\server\share\My...Project`, "my-project"},
		{"/private/checkout/---", "project"},
	} {
		args := daemonArgs("store", tc.input)
		want := []string{"daemon", "run", "--dir", "store", "--idle-exit", DefaultIdleExit.String(), "--started-by", tc.want}
		if !slices.Equal(args, want) {
			t.Error("daemon launch must pass only the normalized project ID as its origin")
		}
	}
}
