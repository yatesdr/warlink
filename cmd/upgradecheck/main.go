// Command upgradecheck inspects a site config without saving it or contacting PLCs.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
	"warlink/config"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: upgradecheck <config.yaml>")
		return 2
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	var cfg config.Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	flagged := false
	for _, plc := range cfg.PLCs {
		if plc == nil {
			continue
		}
		for _, tag := range plc.Tags {
			name := strings.ToUpper(strings.TrimSpace(tag.Name))
			suffix := strings.TrimLeft(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
			prefix := name[:len(name)-len(suffix)]
			flag := func(kind, reason string) {
				fmt.Fprintf(out, "%s / %s / %s / %s\n", plc.Name, tag.Name, kind, reason)
				flagged = true
			}
			if config.IsPCCC(plc) {
				if tag.Writable {
					flag("PCCC write", "write encoding changed; resolve write testing before upgrade")
				}
				if prefix == "ST" {
					flag("SLC string", "ST value byte order is now corrected; confirm consumers")
				}
				if plc.GetFamily() == config.FamilyPLC5 && (strings.HasPrefix(name, "I:") || strings.HasPrefix(name, "O:")) {
					flag("PLC-5 I/O", "I/O word and bit numbers are now octal; check address")
				}
			}
			if plc.IsOmronFINS() {
				if prefix == "C" || prefix == "T" {
					flag("Omron C/T", "ambiguous area; use CNT/TIM or CIO as intended")
				}
			}
		}
	}
	if flagged {
		return 1
	}
	return 0
}
