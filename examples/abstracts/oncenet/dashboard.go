package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/lnashier/glow"
	"github.com/lnashier/glow/dashboard"
)

var serving bool

// options returns the options of the network. It prints everything that it does, or shows it on the dashboard with -serve.
func options() []glow.NetworkOpt {
	port := flag.Int("serve", 0, "show the network on this port, instead of printing everything that it does")
	flag.Parse()
	if *port == 0 {
		return []glow.NetworkOpt{glow.Verbose()}
	}
	serving = true
	monitor := dashboard.NewMonitor()
	http.Handle("/network/", http.StripPrefix("/network", monitor.Handler("oncenet")))
	addr := fmt.Sprintf("localhost:%d", *port)
	fmt.Printf("watch it on http://%s/network/, and stop it with Ctrl+C\n", addr)
	go func() { fmt.Println("err:", http.ListenAndServe(addr, nil)) }()
	return []glow.NetworkOpt{monitor.Option()}
}

// hold keeps the page after the network has ended, until Ctrl+C is pressed.
func hold() {
	if !serving {
		return
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
}
