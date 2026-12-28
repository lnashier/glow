package glow

// checkCycle reports whether a new link would close a cycle. It ignores removed links.
// The caller must hold the lock of the network.
func (n *Network) checkCycle(from, to string) bool {
	if from == to {
		return true
	}

	cycle := false
	dfs(n, from, func(node string) bool {
		cycle = node == to
		return !cycle
	})

	return cycle
}

func dfs(n *Network, root string, callback func(string) bool) {
	visited := make(map[string]bool)
	var stack []string
	stack = append(stack, root)

	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if !visited[node] {
			if !callback(node) {
				return
			}

			visited[node] = true

			for _, link := range n.ingress[node] {
				if !link.removed.Load() {
					stack = append(stack, link.x.Key())
				}
			}
		}
	}
}

// looped returns the nodes that are part of a cycle. It may include nodes between two cycles.
func (n *Network) looped() map[*Node]bool {
	n.mu.RLock()
	defer n.mu.RUnlock()

	left := make(map[string]bool, len(n.nodes))
	for key := range n.nodes {
		left[key] = true
	}
	// A node without input is not a part of a cycle, and neither are the ones that get data only from such nodes.
	// The same goes for nodes without output.
	peel := func(from, to map[string]map[string]*Link) {
		links := make(map[string]int, len(left))
		var free []string
		for key := range left {
			for other, link := range from[key] {
				if left[other] && !link.removed.Load() {
					links[key]++
				}
			}
			if links[key] == 0 {
				free = append(free, key)
			}
		}
		for len(free) > 0 {
			key := free[len(free)-1]
			free = free[:len(free)-1]
			delete(left, key)
			for other, link := range to[key] {
				if !left[other] || link.removed.Load() {
					continue
				}
				if links[other]--; links[other] == 0 {
					free = append(free, other)
				}
			}
		}
	}
	peel(n.ingress, n.egress)
	peel(n.egress, n.ingress)

	nodes := make(map[*Node]bool, len(left))
	for key := range left {
		nodes[n.nodes[key]] = true
	}
	return nodes
}
