package glow

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestLooped(t *testing.T) {
	for name, tc := range map[string]struct {
		links string
		want  string
	}{
		"line":              {"ab bc cd", ""},
		"diamond":           {"ab ac bd cd", ""},
		"self":              {"ab bb bc", "b"},
		"two":               {"ab bc cb cd", "bc"},
		"branches":          {"ab bc cb bd de ax xy", "bc"},
		"between cycles":    {"ab ba bc cd de ed ef", "abcde"},
		"into and out of":   {"ab bc ca xa cy", "abc"},
		"removed":           {"ab bc -cb", ""},
		"nodes in one loop": {"ab bc cd da", "abcd"},
	} {
		t.Run(name, func(t *testing.T) {
			net := New()
			for _, link := range strings.Fields(tc.links) {
				link, removed := strings.CutPrefix(link, "-")
				from, to := link[:1], link[1:]
				for _, key := range []string{from, to} {
					_, _ = net.AddNode(Key(key), BasicFunc(func(context.Context, any) (any, error) { return nil, nil }))
				}
				if err := net.AddLink(from, to); err != nil {
					t.Fatal(err)
				}
				if removed {
					if err := net.RemoveLink(from, to); err != nil {
						t.Fatal(err)
					}
				}
			}
			var got []string
			for node := range maps.Keys(net.looped()) {
				got = append(got, node.Key())
			}
			slices.Sort(got)
			if strings.Join(got, "") != tc.want {
				t.Errorf("got %v, want %q", got, tc.want)
			}
		})
	}
}
