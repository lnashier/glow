package glow

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

const tmpl = `strict digraph {
  	labelloc="t"
	label="{{ netProp "label" }}"

    node [shape=ellipse]
	{{ range .Nodes -}}
		"{{ nodeKey . }}"
		[
			label="{{ nodeProp "label" . }}",
			style="{{ nodeProp "style" . }}",
			fillcolor="{{ nodeProp "color" . }}"
		];
    {{ end -}}
    {{ range links -}}
        "{{ fromNode . }}" -> "{{ toNode . }}"
		[
			label="{{ linkProp "label" . }}",
			color="{{ linkProp "color" . }}"
			arrowhead="{{ linkProp "arrowhead" . }}"
		];
    {{ end }}
}`

// escapeDOT makes a string safe to use inside a quoted DOT string.
var escapeDOT = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace

// DOT describes the network in the DOT format of Graphviz, with the uptime of nodes and the tally of links.
func DOT(n *Network) ([]byte, error) {
	t := template.New("tmpl")
	t.Funcs(template.FuncMap{
		"links": n.allLinks,
		"nodeKey": func(node *Node) string {
			return escapeDOT(node.Key())
		},
		"fromNode": func(link *Link) string {
			return escapeDOT(link.x.Key())
		},
		"toNode": func(link *Link) string {
			return escapeDOT(link.y.Key())
		},
		"netProp": func(prop string) any {
			switch prop {
			case "label":
				return fmt.Sprintf("Network Uptime: %s\n", n.Uptime())
			default:
				return ""
			}
		},
		"nodeProp": func(prop string, node *Node) any {
			switch prop {
			case "label":
				return fmt.Sprintf("%s\n(%s)", escapeDOT(node.Key()), node.Uptime())
			case "color":
				switch {
				case len(n.Egress(node.Key())) > 0 && node.distributor:
					// node with egress and distributor mode set
					return "lightyellow"
				default:
					return ""
				}
			case "style":
				switch {
				case len(n.Egress(node.Key())) > 0 && node.distributor:
					// node with egress and distributor mode set
					return "filled"
				default:
					return ""
				}
			default:
				return ""
			}
		},
		"linkProp": func(prop string, link *Link) any {
			switch prop {
			case "label":
				return fmt.Sprintf("%d\n  (%s)", link.Tally(), link.Uptime())
			case "color":
				switch {
				case link.paused.Load():
					return "gray"
				case link.removed.Load():
					return "red"
				default:
					return "lightblue"
				}
			case "arrowhead":
				switch {
				case link.paused.Load() || link.removed.Load():
					return "none"
				default:
					return "normal"
				}
			//case "penwidth":
			default:
				return ""
			}
		},
	})

	_, err := t.Parse(tmpl)
	if err != nil {
		return nil, err
	}

	var tpl bytes.Buffer
	if err = t.Execute(&tpl, n); err != nil {
		return nil, err
	}
	return tpl.Bytes(), nil
}

// Draw saves the network to a file in the DOT format of Graphviz, see [DOT]. It creates missing directories.
func (n *Network) Draw(name string) error {
	data, err := DOT(n)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	return os.WriteFile(name, data, 0o644)
}
