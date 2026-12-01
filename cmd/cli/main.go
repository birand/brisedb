package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/birand/brisedb/pkg/brisedb"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "reclaim-volumes" {
		if err := runReclaimVolumes(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	db, err := brisedb.NewBriseDB("brisedb-data")
	if err != nil {
		logger.Error("failed to create database", "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := db.Close(); err != nil {
			logger.Error("database close failed", "error", err)
		}
	}()

	session := db.NewSession()
	reader := bufio.NewReader(os.Stdin)

	for {
		fmt.Printf("> ")
		input, readErr := reader.ReadString('\n')
		command, args := parseCommand(input)
		if command == "STOP" {
			return
		}

		if err := executeCommand(db, session, command, args); err != nil {
			logger.Error("command failed", "error", err)
		}
		if readErr != nil {
			return
		}
	}
}

func runReclaimVolumes(args []string) error {
	flags := flag.NewFlagSet("reclaim-volumes", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	dataDir := flags.String("data", "", "database data directory")
	apply := flags.Bool("apply", false, "delete unused volume files (default is dry-run)")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if *dataDir == "" {
		return fmt.Errorf("reclaim-volumes requires --data DIR")
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", flags.Args())
	}

	volumes, reclaimErr := brisedb.ReclaimUnusedVolumes(*dataDir, *apply)
	result := struct {
		Applied bool                    `json:"applied"`
		Volumes []brisedb.ReclaimVolume `json:"volumes"`
	}{Applied: *apply, Volumes: volumes}
	if result.Volumes == nil {
		result.Volumes = []brisedb.ReclaimVolume{}
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return fmt.Errorf("encode reclaim result: %w", err)
	}
	if reclaimErr != nil {
		return reclaimErr
	}
	return nil
}

func parseCommand(input string) (string, []string) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", nil
	}
	parts := strings.Fields(input)
	return parts[0], parts[1:]
}

func executeCommand(db *brisedb.BriseDB, session *brisedb.Session, command string, args []string) error {
	switch command {
	case "BEGIN":
		return session.TryBeginTransaction()
	case "ROLLBACK":
		return session.RollbackTransaction()
	case "COMMIT":
		return session.CommitTransaction()
	case "SET":
		if len(args) < 2 {
			return fmt.Errorf("ERROR: Missing key or value argument for SET")
		}
		return session.Set(args[0], args[1])
	case "GET":
		if len(args) < 1 {
			return fmt.Errorf("ERROR: Missing key argument for GET")
		}
		if val, ok := session.Get(args[0]); ok {
			fmt.Println(val)
		} else {
			fmt.Printf("%s not set\n", args[0])
		}
	case "DELETE":
		if len(args) < 1 {
			return fmt.Errorf("ERROR: Missing key argument for DELETE")
		}
		return session.Delete(args[0])
	case "COUNT":
		if len(args) < 1 {
			return fmt.Errorf("ERROR: Missing value argument for COUNT")
		}
		fmt.Println(session.Count(args[0]))
	case "COMPACT":
		return db.Compact()
	case "":
		// Empty command, do nothing
	default:
		return fmt.Errorf("ERROR: Unrecognized Operation %s", command)
	}
	return nil
}
