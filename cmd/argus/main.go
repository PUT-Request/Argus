package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"argus/internal/config"
	"argus/internal/runtime"
	"argus/internal/store"
	"argus/internal/tui"
	tea "charm.land/bubbletea/v2"
)

func run() error {
	flags := flag.NewFlagSet("argus", flag.ContinueOnError)
	configPath := flags.String("config", "config.yaml", "YAML configuration path")
	resume := flags.String("resume", "", "Session ID to resume")
	check := flags.Bool("check-config", false, "Validate configuration and exit")
	if err := flags.Parse(os.Args[1:]); err != nil {
		return err
	}
	workspace := "."
	if flags.NArg() > 1 {
		return fmt.Errorf("usage: argus [--config path] [--resume id] [directory]")
	}
	if flags.NArg() == 1 {
		workspace = flags.Arg(0)
	}
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return err
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		return err
	}
	info, err := os.Stat(workspace)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("workspace must be a directory")
	}
	c, err := config.Load(*configPath, workspace)
	if err != nil {
		return err
	}
	if *check {
		fmt.Println("Configuration valid")
		return nil
	}
	if err = os.MkdirAll(filepath.Dir(c.Storage.Path), 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(c.Storage.Path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("another Argus process is using this database")
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	s, err := store.Open(c.Storage.Path)
	if err != nil {
		return err
	}
	defer s.Close()
	engine, err := runtime.New(c, s, workspace, *resume)
	if err != nil {
		return err
	}
	defer engine.Close()
	_, err = tea.NewProgram(tui.New(engine)).Run()
	return err
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "argus:", err)
		os.Exit(1)
	}
}
