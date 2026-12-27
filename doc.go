// Package glow runs networks of functions that process data concurrently.
//
// A [Network] is made of nodes connected by links. Each [Node] runs a function on the data it receives, and sends the
// results to the next nodes. The network passes the data, and takes care of starting, stopping and errors.
//
// Most programs don't use this package alone:
//   - Package [github.com/lnashier/glow/pipe] builds type-safe pipelines, with retries, batches, rate limits and metrics.
//     Start there.
//   - Package [github.com/lnashier/glow/typed] adds type-safe nodes, for networks that are not pipelines.
//
// The options of this package, such as [StopGracetime], [StopOnDone] and [Logger], work with all of them.
package glow
