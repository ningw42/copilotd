package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

type commandResult struct {
	Argv    []string `json:"argv"`
	Exit    int      `json:"exit"`
	Elapsed string   `json:"elapsed"`
	Output  string   `json:"output_file"`
	Error   string   `json:"error,omitempty"`
}

type verification struct {
	dir      string
	env      []string
	stderr   io.Writer
	commands []commandResult
}

// capture also returns stdout for commands whose output we inspect.
func (v *verification) capture(log string, argv ...string) (string, error) {
	if err := v.execute(log, argv...); err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(v.dir, log))
	return string(data), err
}

// Keep stderr out of raw go test -json streams. Record the child's status
// independently of any error copying or closing the evidence.
func (v *verification) execute(log string, argv ...string) error {
	file, err := os.Create(filepath.Join(v.dir, log))
	if err != nil {
		return err
	}
	stderr, err := os.OpenFile(filepath.Join(v.dir, "stderr.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return errors.Join(err, file.Close())
	}
	command := exec.Command(argv[0], argv[1:]...)
	command.Env = v.env
	command.Stdout = io.MultiWriter(file, os.Stdout)
	command.Stderr = io.MultiWriter(stderr, v.stderr)
	start := time.Now()
	runErr := command.Run()
	result := commandResult{Argv: argv, Exit: command.ProcessState.ExitCode(), Elapsed: time.Since(start).String(), Output: log}
	if runErr != nil {
		result.Error = runErr.Error()
	}
	v.commands = append(v.commands, result)
	fmt.Printf("%s: exit %d (%s)\n", log, result.Exit, result.Elapsed)
	if err := errors.Join(runErr, file.Close(), stderr.Close(), v.json("commands.json", v.commands)); err != nil {
		return fmt.Errorf("%s: %w", log, err)
	}
	return nil
}

func (v *verification) json(name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(v.dir, name), append(data, '\n'), 0600)
}
