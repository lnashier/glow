package main

import (
	"flag"
	"fmt"
	"net/http"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/dashboard"
)

// options returns the options of the network. It prints everything that it does, or shows it on the dashboard with -serve.
func options() []glow.NetworkOpt {
	port := flag.Int("serve", 0, "show the network on this port, instead of printing everything that it does")
	flag.Parse()
	if *port == 0 {
		return []glow.NetworkOpt{glow.Verbose()}
	}
	monitor := dashboard.NewMonitor()
	http.Handle("/network/", http.StripPrefix("/network", monitor.Handler("pingponginfiniteseednet")))
	addr := fmt.Sprintf("localhost:%d", *port)
	fmt.Printf("watch it on http://%s/network/, and stop it with Ctrl+C\n", addr)
	go func() { fmt.Println("err:", http.ListenAndServe(addr, nil)) }()
	return []glow.NetworkOpt{monitor.Option()}
}
