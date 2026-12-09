// pi-helper is a daemon that monitors Raspberry Pi system state and exposes
// simplified environment variables via /run/pi-helper.env.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/sweeney/pi-helper/internal/daemon"
)

var version = "dev"

func main() {
	def := daemon.DefaultConfig()
	var (
		envFile           = flag.String("env-file", def.EnvFilePath, "Path to env file")
		pollInterval      = flag.Duration("poll-interval", def.PollInterval, "Polling interval")
		verbose           = flag.Bool("verbose", def.Verbose, "Enable verbose logging")
		showVersion       = flag.Bool("version", false, "Print version and exit")
		wifiRecoveryDelay = flag.Duration("wifi-recovery-delay", def.WifiRecoveryDelay, "Grace period before wifi recovery nudge (0 disables)")
		wifiRecoveryMax   = flag.Duration("wifi-recovery-max-delay", def.WifiRecoveryMax, "Longest wait between repeated recovery attempts while wifi stays down")
		recoveryTimeout   = flag.Duration("wifi-recovery-timeout", def.RecoveryTimeout, "Deadline for a single recovery attempt")
		recoveryMinDelay  = flag.Duration("wifi-recovery-min-delay", def.WifiRecoveryMinDelay, "Least wait after a drop before an attempt, unless NetworkManager has given up (no-secrets)")
		noSecretsRetry    = flag.Duration("wifi-recovery-no-secrets-retry", def.WifiRecoveryNoSecretsRetry, "Wait after an attempt that failed for want of secrets, instead of doubling (0 doubles)")
		checkJournal      = flag.Bool("wifi-recovery-check-journal", !def.WifiRecoveryNoJournalCheck, "On a drop, read NetworkManager's journal to skip the wait if it has given up (no-secrets)")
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

		WifiRecoveryMinDelay:       *recoveryMinDelay,
		WifiRecoveryNoSecretsRetry: *noSecretsRetry,
		WifiRecoveryNoJournalCheck: !*checkJournal,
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
