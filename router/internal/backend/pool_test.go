package backend

import (
	"testing"
)

func addrs(bs []*Backend) []string {
	var out []string
	for _, b := range bs {
		out = append(out, b.Addr)
	}
	return out
}

func TestPoolUpdate(t *testing.T) {
	p := NewPool()
	p.Update([]string{"http://b:1", "http://a:1"})
	if got := addrs(p.All()); len(got) != 2 || got[0] != "http://a:1" {
		t.Fatalf("All = %q", got)
	}
	a := p.All()[0]

	// a stays, b leaves, c joins; a keeps its identity (and so its state).
	p.Update([]string{"http://a:1", "http://c:1", "not a url"})
	got := p.All()
	if len(got) != 2 || got[0] != a || got[1].Addr != "http://c:1" {
		t.Fatalf("All = %q", addrs(got))
	}

	p.Update(nil)
	if len(p.All()) != 0 {
		t.Fatal("pool should be empty")
	}
}
