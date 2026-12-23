package identity

import (
	"runtime"
	"strings"
	"testing"
)

func TestDefaults(t *testing.T) {
	if got := Name(); got != "cached" {
		t.Errorf("Name() = %q, want cached", got)
	}
	if got := Version(); got != "unknown" {
		t.Errorf("Version() = %q, want unknown", got)
	}
	if got := Commit(); got != "unknown" {
		t.Errorf("Commit() = %q, want unknown", got)
	}
	if got := BuildDate(); got != "unknown" {
		t.Errorf("BuildDate() = %q, want unknown", got)
	}
	if got := Dirty(); got != "unknown" {
		t.Errorf("Dirty() = %q, want unknown", got)
	}
	if IsDirty() {
		t.Error("IsDirty() = true, want false for unknown dirtyFlag")
	}
}

func TestDerivedRuntimeIdentity(t *testing.T) {
	if got, want := GoVersion(), runtime.Version(); got != want {
		t.Errorf("GoVersion() = %q, want %q", got, want)
	}
	if got, want := Platform(), runtime.GOOS+"/"+runtime.GOARCH; got != want {
		t.Errorf("Platform() = %q, want %q", got, want)
	}
}

func TestSummaryAndUserAgent(t *testing.T) {
	wantSummary := "cached unknown unknown unknown (" + runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH + ")"
	if got := Summary(); got != wantSummary {
		t.Errorf("Summary() = %q, want %q", got, wantSummary)
	}
	wantUA := "cached/unknown (" + runtime.GOOS + "; " + runtime.GOARCH + ") " + runtime.Version() + " commit/unknown"
	if got := UserAgent(); got != wantUA {
		t.Errorf("UserAgent() = %q, want %q", got, wantUA)
	}
	if !strings.HasPrefix(Summary(), "cached ") {
		t.Errorf("Summary() = %q, want cached prefix", Summary())
	}
}
