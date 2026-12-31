package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDecodeHelperContract(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "tinyasr_helper")
	script := `#!/bin/sh
set -eu
[ "$#" = 1 ] && [ "$1" = --serve ] || exit 10
printf 'READY\n'
for reply in first other; do
  pcm=$(dd bs=1 count=8 2>/dev/null | od -An -v -tx1 | tr -d '[:space:]')
  if [ "$reply" = first ]; then
    [ "$pcm" = 040000803412feff ] || exit 11
  else
    [ "$pcm" = 040000003412feff ] || exit 11
  fi
  printf '\005\000\000\000%s\014\000\000\000backend=cpu\n' "$reply"
done
printf '\377\377\377\377'
`
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	d := &decoder{path: helper}
	defer d.close()
	for _, want := range []string{"first", "other"} {
		out, err := d.decode(t.Context(), []int16{0x1234, -2}, want == "first")
		if err != nil || out.Transcript != want || out.Backend != "cpu" {
			t.Fatalf("helper contract: %+v: %v", out, err)
		}
	}
	if _, err := d.decode(t.Context(), []int16{1}, false); err == nil || d.cmd != nil {
		t.Fatalf("failed worker was not discarded: %v", err)
	}
}
