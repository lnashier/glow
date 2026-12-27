package glow_test

import (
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
