package main

import (
	"fmt"
	"hash/fnv"
)

const pages = 200

// Page is what a fetcher gets.
type Page struct {
	URL   string
	Links []string
}

// website stands for a real one, so that nothing is needed from the internet. Every page can be reached from the first one, and
// most of them in more than one way.
func website(url string) Page {
	n := 0
	_, _ = fmt.Sscanf(url, "/page%d", &n)
	p := Page{URL: url}
	add := func(n int) {
		if n < pages {
			p.Links = append(p.Links, fmt.Sprintf("/page%d", n))
		}
	}
	for i := range 3 {
		add(3*n + i + 1)
	}
	h := fnv.New32()
	_, _ = h.Write([]byte(url))
	add(1 + int(h.Sum32())%(pages-1))
	return p
}
