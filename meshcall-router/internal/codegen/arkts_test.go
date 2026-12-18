package codegen

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/t4wefan/meshcall/meshcall-router/internal/contract"
)

func TestArkTSLookupAndTargetPath(t *testing.T) {
	target, ok := LookupTarget("arkts")
	if !ok {
		t.Fatal("arkts target not registered")
	}
	if target.Extension != ".ets" || target.Golden != "client.ets" {
		t.Fatalf("unexpected target metadata: %+v", target)
	}
	doc, err := contract.Load(filepath.Join("testdata", "greeting", "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := doc.Select("")
	if err != nil {
		t.Fatal(err)
	}
	if got := TargetPath(target, svc, "out", TargetOptions{}); got != filepath.Join("out", "GreetingServiceClient.ets") {
		t.Fatalf("TargetPath dir = %q", got)
	}
	if got := TargetPath(target, svc, "custom.ets", TargetOptions{}); got != "custom.ets" {
		t.Fatalf("TargetPath file = %q", got)
	}
}

func TestArkTSGeneratedCodeIsStrictArkTS(t *testing.T) {
	cases, err := filepath.Glob("testdata/*/contract.json")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{
		": any",
		": unknown",
		"<any>",
		"<unknown>",
		"this.#",
		"...",
		"Omit<",
		"Partial<",
		"Symbol.",
	}
	for _, path := range cases {
		doc, err := contract.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		svc, err := doc.Select("")
		if err != nil {
			t.Fatal(err)
		}
		got := RenderArkTSClient(svc, ArkTSOptions{})
		for _, bad := range forbidden {
			if strings.Contains(got, bad) {
				t.Errorf("%s: generated ArkTS contains forbidden syntax %q", path, bad)
			}
		}
	}
}
