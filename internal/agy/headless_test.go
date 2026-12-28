package agy

import (
	"reflect"
	"testing"
)

func TestHeadlessArgs(t *testing.T) {
	h := NewHeadlessRuntime("/tmp/ws", "", "")
	got := h.agyArgs("hello", h.effectiveModel(""))
	want := []string{
		"-p", "hello",
		"--output-format", "json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("agyArgs() = %#v, want %#v", got, want)
	}

	hConfigured := NewHeadlessRuntime("/tmp/ws", "default-model", "medium")
	gotDefault := hConfigured.agyArgs("hello", hConfigured.effectiveModel(""))
	wantDefault := []string{
		"-p", "hello",
		"--output-format", "json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
		"--model", "default-model",
		"--effort", "medium",
	}
	if !reflect.DeepEqual(gotDefault, wantDefault) {
		t.Fatalf("agyArgs(default) = %#v, want %#v", gotDefault, wantDefault)
	}

	gotOverride := hConfigured.agyArgs("hello", hConfigured.effectiveModel("override-model"))
	wantOverride := []string{
		"-p", "hello",
		"--output-format", "json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
		"--model", "override-model",
		"--effort", "medium",
	}
	if !reflect.DeepEqual(gotOverride, wantOverride) {
		t.Fatalf("agyArgs(override) = %#v, want %#v", gotOverride, wantOverride)
	}
}
