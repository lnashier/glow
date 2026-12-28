package main

import (
	"testing"

	"github.com/lnashier/glow/pipe"
	"github.com/lnashier/glow/pipe/queuetest"
)

func TestAdapter(t *testing.T) {
	queuetest.Run(t, func(*testing.T) pipe.Queue { return &Adapter{&Service{}} })
}
