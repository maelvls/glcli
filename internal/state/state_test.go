package state

import (
	"path/filepath"
	"testing"
)

func TestSaveLoad(t *testing.T) {
	t.Setenv("GLCLI_STATE_DIR", t.TempDir())
	p, err := Path("mr", "gitlab.com/g/p!1", "push,comment")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := Path("mr", "gitlab.com/g/p!1", "comment")
	if p == other {
		t.Error("different flags must give different state files")
	}
	if filepath.Base(filepath.Dir(p)) != "mr" {
		t.Errorf("path %s not under mr/", p)
	}
	var v struct{ N int }
	if ok, err := Load(p, &v); ok || err != nil {
		t.Fatalf("missing file: got %v, %v", ok, err)
	}
	v.N = 3
	if err := Save(p, v); err != nil {
		t.Fatal(err)
	}
	var w struct{ N int }
	if ok, err := Load(p, &w); !ok || err != nil || w.N != 3 {
		t.Fatalf("got %v %v %+v", ok, err, w)
	}
}
