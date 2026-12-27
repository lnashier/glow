package help

import (
	"github.com/lnashier/glow"
	"os"
	"path/filepath"
)

// Draw saves the network to a file in the DOT format of Graphviz. It creates missing directories.
func Draw(net *glow.Network, name string) error {
	data, err := glow.DOT(net)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	return os.WriteFile(name, data, 0o644)
}
