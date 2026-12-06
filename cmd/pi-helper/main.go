// pi-helper is a daemon that monitors Raspberry Pi system state and exposes
// simplified environment variables via /run/pi-helper.env.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/sweeney/pi-helper/internal/daemon"
)

var version = "dev"

func main() {
	var (
		envFile           = flag.String("env-file", "/run/pi-helper.env", "Path to env file")
		pollInterval      = flag.Duration("poll-interval", 30*time.Second, "Polling interval")
		verbose           = flag.Bool("verbose", false, "Enable verbose logging")
		showVersion       = flag.Bool("version", false, "Print version and exit")
		wifiRecoveryDelay = flag.Duration("wifi-recovery-delay", 60*time.Second, "Grace period before wifi recovery nudge (0 disables)")
		wifiRecoveryMax   = flag.Duration("wifi-recovery-max-delay", 10*time.Minute, "Longest wait between repeated recovery attempts while wifi stays down")
		recoveryTimeout   = flag.Duration("wifi-recovery-timeout", 2*time.Minute, "Deadline for a single recovery attempt")
	)

	flag.Parse()

	if *showVersion {
		fmt.Printf("pi-helper version %s\n", version)
		os.Exit(0)
	}

	config := daemon.Config{
		EnvFilePath:       *envFile,
		PollInterval:      *pollInterval,
		Verbose:           *verbose,
		WifiRecoveryDelay: *wifiRecoveryDelay,
		WifiRecoveryMax:   *wifiRecoveryMax,
		RecoveryTimeout:   *recoveryTimeout,
	}
	if err := config.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}

	d := daemon.New(config)
	if err := d.Run(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
