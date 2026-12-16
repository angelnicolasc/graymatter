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
		args := daemonArgs("store", tc.input, PausePolicy{Client: true})
		want := []string{"daemon", "run", "--dir", "store", "--idle-exit", DefaultIdleExit.String(), "--started-by", tc.want, "--client-start"}
		if !slices.Equal(args, want) {
			t.Error("daemon launch must pass only the normalized project ID as its origin")
		}
	}
}

func TestDaemonArgsCarryOnlyObservedPauseAndProviderFamily(t *testing.T) {
	prior := OpenState{Phase: "paused", Provider: "ollama:private-model", PID: 42, Started: 123}
	base := daemonArgs("store", "project", PausePolicy{Client: true})
	for _, tc := range []struct {
		intent OpenIntent
		extra  []string
	}{
		{OpenIntent{ResumePaused: true}, []string{"--pause-owner", "42-123", "--resume-paused"}},
		{OpenIntent{ExplicitFamily: "openai:private-model"}, []string{"--pause-owner", "42-123", "--resume-family", "openai"}},
		{OpenIntent{ExplicitFamily: "ollama:another-model"}, nil},
		{OpenIntent{ExplicitFamily: "/private/path"}, nil},
	} {
		args := daemonArgs("store", "project", tc.intent.pausePolicy(prior))
		if !slices.Equal(args, append(slices.Clone(base), tc.extra...)) {
			t.Fatal("daemon received an incorrect or private resume argument")
		}
		if args := daemonArgs("store", "project", tc.intent.pausePolicy(OpenState{})); !slices.Equal(args, base) {
			t.Fatal("daemon received permission without an observed pause")
		}
	}
}
