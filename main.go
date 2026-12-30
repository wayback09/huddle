// Huddle is one terminal chat for several AI coding agents.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"huddle/internal/bridge"
	"huddle/internal/config"
	"huddle/internal/room"
	"huddle/internal/ui"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "mcp" { // started by the agents
		if err := bridge.ServeMCP(os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "huddle:", err)
		os.Exit(1)
	}
}

func run() error {
	last := flag.Bool("c", false, "continue the latest chat of this folder")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: huddle [-c] [folder]\n\nOne chat for all your AI agents. Settings: %s\n\n", config.Path())
		flag.PrintDefaults()
	}
	flag.Parse()
	dir, err := filepath.Abs(flag.Arg(0))
	if err != nil {
		return err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return err
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	var r *room.Room
	if *last {
		for _, m := range room.List(cfg.DataDir) {
			if m.Dir == dir {
				if r, err = room.Open(cfg, m.ID); err != nil {
					return err
				}
				break
			}
		}
	}
	if r == nil {
		if r, err = room.New(cfg, dir); err != nil {
			return err
		}
	}
	return ui.Run(cfg, r)
}
