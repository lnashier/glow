package glow_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lnashier/glow"
)

func TestDOTEscapesKeys(t *testing.T) {
	net := glow.New()
	addNode(t, net, `say "hi"`, counter(&atomic.Int64{}))
	addNode(t, net, `dir\`, counter(&atomic.Int64{}))
	addLink(t, net, `say "hi"`, `dir\`)

	data, err := glow.DOT(net)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"say \"hi\"" -> "dir\\"`,
		`label="say \"hi\"`,
		`label="dir\\`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("%s is missing in\n%s", want, data)
		}
	}
}

func TestDraw(t *testing.T) {
	net := glow.New()
	addNode(t, net, "a", counter(&atomic.Int64{}))
	addNode(t, net, "b", counter(&atomic.Int64{}))
	addLink(t, net, "a", "b")

	name := filepath.Join(t.TempDir(), "missing", "dir", "network.gv")
	for range 2 { // the second time replaces the file
		if err := net.Draw(name); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), `"a" -> "b"`); got != 1 {
		t.Errorf("link is drawn %d times, want 1, in\n%s", got, data)
	}

	// a file can't be used as a directory
	if err = net.Draw(filepath.Join(name, "network.gv")); err == nil {
		t.Error("no error for a bad path")
	}
}
