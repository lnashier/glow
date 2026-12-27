package help

import (
	"github.com/lnashier/glow"
	"os"
	"path/filepath"
)

// Draw generates a DOT description of the glow.Network and saves it to the specified path.
// Missing directories are created.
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
