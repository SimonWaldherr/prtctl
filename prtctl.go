package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v3/net"
	"github.com/shirou/gopsutil/v3/process"
	"github.com/spf13/cobra"
)

const defaultTimeout = 5 * time.Second

type ListenerInfo struct {
	PID      int32  `json:"pid"`
	User     string `json:"user,omitempty"`
	Command  string `json:"command,omitempty"`
	Endpoint string `json:"endpoint"`
}

func findListeners(ctx context.Context, port uint16) ([]ListenerInfo, error) {
	// net.ConnectionsWithContext unterstützt Filter über kind
	conns, err := net.ConnectionsWithContext(ctx, "tcp")
	if err != nil {
		return nil, fmt.Errorf("verbindungsliste lesen: %w", err)
	}
	m := make(map[int32]ListenerInfo)
	for _, c := range conns {
		if c.Status != "LISTEN" {
			continue
		}
		if c.Laddr.Port != uint32(port) {
			continue
		}
		pid := c.Pid
		endpoint := fmt.Sprintf("%s:%d", c.Laddr.IP, c.Laddr.Port)

		info := ListenerInfo{
			PID:      pid,
			Endpoint: endpoint,
		}

		// Versuche Prozessinfo zu holen; wenn’s fehlschlägt, trotzdem weitermachen
		if pid != 0 {
			proc, perr := process.NewProcess(pid)
			if perr == nil {
				if name, err := proc.Name(); err == nil {
					info.Command = name
				}
				if username, err := proc.Username(); err == nil {
					info.User = username
				}
			}
		}

		m[pid] = info
	}

	var out []ListenerInfo
	for _, v := range m {
		out = append(out, v)
	}
	return out, nil
}

func killProcess(pid int32, sig syscall.Signal) error {
	proc, err := os.FindProcess(int(pid))
	if err != nil {
		return fmt.Errorf("prozess %d nicht gefunden: %w", pid, err)
	}
	// Auf Windows ignorieren wir Signal und nutzen Kill
	if isWindows() {
		return proc.Kill()
	}
	// Erst freundliches Signal
	if sig != syscall.SIGKILL {
		if err := proc.Signal(sig); err != nil {
			return fmt.Errorf("sendes signal %s an %d fehlgeschlagen: %w", sig, pid, err)
		}
		// kurz warten, ob es verschwindet
		time.Sleep(500 * time.Millisecond)
		// prüfen, ob Prozess noch existiert
		if err := proc.Signal(syscall.Signal(0)); err == nil {
			// noch da, erzwingend
			if err := proc.Kill(); err != nil {
				return fmt.Errorf("konnte prozess %d nicht erzwingend beenden: %w", pid, err)
			}
		}
		return nil
	}
	// direkt KILL
	if err := proc.Kill(); err != nil {
		return fmt.Errorf("konnte prozess %d nicht killen: %w", pid, err)
	}
	return nil
}

func isWindows() bool {
	return strings.Contains(strings.ToLower(os.Getenv("OS")), "windows") || os.PathSeparator == '\\'
}

func main() {
	var (
		jsonOut   bool
		yes       bool
		signalStr string
		timeout   time.Duration
	)

	root := &cobra.Command{
		Use:   "prtctl",
		Short: "Zeigt Prozesse, die auf einem Port lauschen, oder beendet sie.",
	}

	root.PersistentFlags().BoolVar(&jsonOut, "json", false, "Maschinenlesbare JSON-Ausgabe (nur bei info)")
	root.PersistentFlags().DurationVar(&timeout, "timeout", defaultTimeout, "Timeout für das Scannen von Verbindungen")

	infoCmd := &cobra.Command{
		Use:   "info <port>",
		Short: "Zeigt Prozesse, die auf dem angegebenen Port lauschen.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := parsePort(args[0])
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			listeners, err := findListeners(ctx, p)
			if err != nil {
				return err
			}
			if len(listeners) == 0 {
				fmt.Printf("Kein Prozess lauscht auf Port %d.\n", p)
				return nil
			}
			if jsonOut {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(listeners)
			}
			fmt.Printf("Prozesse auf Port %d (LISTEN):\n", p)
			fmt.Printf("PID\tUSER\tCOMMAND\tENDPOINT\n")
			for _, li := range listeners {
				fmt.Printf("%d\t%s\t%s\t%s\n",
					li.PID,
					emptyToDash(li.User),
					emptyToDash(li.Command),
					li.Endpoint,
				)
			}
			return nil
		},
	}

	killCmd := &cobra.Command{
		Use:   "kill <port>",
		Short: "Beendet Prozesse, die auf dem angegebenen Port lauschen.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := parsePort(args[0])
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			listeners, err := findListeners(ctx, p)
			if err != nil {
				return err
			}
			if len(listeners) == 0 {
				fmt.Printf("Kein Prozess lauscht auf Port %d.\n", p)
				return nil
			}
			fmt.Printf("Gefundene Prozesse auf Port %d:\n", p)
			fmt.Printf("PID\tUSER\tCOMMAND\tENDPOINT\n")
			for _, li := range listeners {
				fmt.Printf("%d\t%s\t%s\t%s\n",
					li.PID,
					emptyToDash(li.User),
					emptyToDash(li.Command),
					li.Endpoint,
				)
			}
			if !yes {
				fmt.Print("\nMit SIGTERM beenden? [y/N] ")
				var resp string
				_, _ = fmt.Fscanln(os.Stdin, &resp)
				if strings.ToLower(strings.TrimSpace(resp)) != "y" {
					fmt.Println("Abgebrochen.")
					return nil
				}
			}
			// Signal auflösen
			var sig syscall.Signal = syscall.SIGTERM
			if signalStr != "" && !isWindows() {
				switch strings.ToUpper(signalStr) {
				case "TERM":
					sig = syscall.SIGTERM
				case "INT":
					sig = syscall.SIGINT
				case "KILL":
					sig = syscall.SIGKILL
				case "HUP":
					sig = syscall.SIGHUP
				default:
					return fmt.Errorf("unbekanntes signal: %s", signalStr)
				}
			}
			var failed []string
			for _, li := range listeners {
				if err := killProcess(li.PID, sig); err != nil {
					failed = append(failed, fmt.Sprintf("PID %d: %v", li.PID, err))
				} else {
					fmt.Printf("PID %d beendet.\n", li.PID)
				}
			}
			if len(failed) > 0 {
				fmt.Fprintf(os.Stderr, "Einige Kills schlugen fehl:\n%s\n", strings.Join(failed, "\n"))
				return errors.New("einige prozesse konnten nicht beendet werden")
			}
			return nil
		},
	}

	killCmd.Flags().BoolVarP(&yes, "yes", "y", false, "Automatisch ohne Rückfrage killen")
	killCmd.Flags().StringVar(&signalStr, "signal", "TERM", "Signal zum Senden (TERM, INT, KILL, HUP). Auf Windows ignoriert.")
	root.AddCommand(infoCmd, killCmd)

	// Handle CTRL+C sauber
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	_ = ctx

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func parsePort(s string) (uint16, error) {
	pn, err := strconv.Atoi(s)
	if err != nil || pn <= 0 || pn > 65535 {
		return 0, fmt.Errorf("ungültiger port: %s", s)
	}
	return uint16(pn), nil
}

func emptyToDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

