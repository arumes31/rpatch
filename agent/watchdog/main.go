package main

import (
	"log"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

var execCommand = exec.Command

func main() {
	agentPath := parseArgs(os.Args)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	runWatchdog(agentPath, sigChan)
}

func parseArgs(args []string) string {
	agentPath := "/usr/local/bin/rpatch-agent"
	if len(args) > 1 {
		agentPath = args[1]
	}
	return agentPath
}

func runWatchdog(agentPath string, sigChan <-chan os.Signal) {
	// #nosec G706 -- %q escapes newlines and other control characters in the local command-line argument.
	log.Printf("Starting rpatch Watchdog for %q", agentPath)

	for {
		cmd := execCommand(agentPath)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		log.Printf("Watchdog: Starting agent...")
		err := cmd.Start()
		if err != nil {
			log.Printf("Watchdog: Failed to start agent: %v. Retrying in 10s...", err)
			select {
			case <-sigChan:
				return
			case <-time.After(10 * time.Second):
				continue
			}
		}

		done := make(chan error, 1)
		go func() {
			done <- cmd.Wait()
		}()

		select {
		case sig := <-sigChan:
			log.Printf("Watchdog received signal: %v", sig)
			if cmd.Process != nil {
				_ = cmd.Process.Signal(sig)
			}
			select {
			case err := <-done:
				log.Printf("Watchdog: agent exited: %v", err)
			case <-time.After(10 * time.Second):
				log.Printf("Watchdog: Agent did not exit in time, killing.")
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
			}
			log.Println("Watchdog exiting cleanly.")
			return
		case err := <-done:
			if err != nil {
				log.Printf("Watchdog: Agent exited with error: %v", err)
			} else {
				log.Printf("Watchdog: Agent exited cleanly.")
			}
		}

		log.Println("Watchdog: Restarting agent in 5 seconds...")
		select {
		case <-sigChan:
			return
		case <-time.After(5 * time.Second):
		}
	}
}
