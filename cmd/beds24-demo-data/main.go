// Command beds24-demo-data fills an empty Beds24 test account with invented
// data for a demonstration of the connector: one property, three room types,
// a calendar that is open for sale, and ten bookings around today.
//
//	go run ./cmd/beds24-demo-data
//
// It asks for one thing, an invite code from the test account, and reads it
// from standard input so that the code does not end up in the shell's
// history. Create the code in Beds24 under Settings, Marketplace, API, with
// read and write ticked for bookings, bookings-personal, bookings-financial,
// inventory and properties.
//
// The program is not part of the server and is not in the container image.
// It is the only code in this repository that creates anything in Beds24,
// and it refuses to do so in an account that does not look like an empty
// test account. All the logic is in internal/demodata.
//
// It follows the rule in CLAUDE.md: a whole run is about eleven requests,
// and it can be run again after a failure without making anything twice.
//
// Run again later, it puts its bookings back as planned. That needs access
// to the account again: a new invite code, or -keep-access on the first run,
// which keeps the program's access in a local file until -forget removes it.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sliproad/beds24-mcp/internal/beds24"
	"github.com/sliproad/beds24-mcp/internal/demodata"
)

// tokenFile is where the program keeps its access to the account between a
// run that did not finish and the next one. The folder is in .gitignore.
const tokenFile = "data/demo-data.token"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	dryRun := flag.Bool("dry-run", false, "print the plan with its dates and contact nobody")
	dayFlag := flag.String("day", "", "the day the data is laid out around, YYYY-MM-DD (default: today)")
	force := flag.Bool("force", false, "go ahead in an account that has several properties or bookings of its own")
	keep := flag.Bool("keep-access", false, "keep the program's access to the account after a clean run, so that it can be run again later without a new invite code; -forget removes it")
	forget := flag.Bool("forget", false, "remove the access the program has kept, and do nothing else")
	baseURL := flag.String("api", beds24.DefaultBaseURL, "address of the Beds24 API")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Fills an empty Beds24 test account with invented data for a demonstration.")
		fmt.Fprintln(flag.CommandLine.Output(), "It asks for an invite code from that account. See the README, \"Invented data for a test account\".")
		fmt.Fprintln(flag.CommandLine.Output())
		flag.PrintDefaults()
	}
	flag.Parse()

	day := time.Now()
	if *dayFlag != "" {
		parsed, err := time.Parse("2006-01-02", *dayFlag)
		if err != nil {
			return fmt.Errorf("-day must be a date written YYYY-MM-DD, for example 2027-01-15")
		}
		day = parsed
	}
	options := demodata.Options{
		Plan:      demodata.NewPlan(day),
		BaseURL:   *baseURL,
		UserAgent: "beds24-mcp-demo-data (+https://github.com/sliproad/beds24-mcp)",
		DryRun:    *dryRun,
		Force:     *force,
		Out:       os.Stdout,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	saved := readSavedToken()
	if *forget {
		if saved == "" {
			fmt.Println("No access is kept.")
			return nil
		}
		return removeAccess(ctx, options, saved)
	}

	if !options.DryRun {
		if saved != "" {
			fmt.Println("Going on with the access an earlier run kept. No invite code is needed.")
			options.RefreshToken = saved
		} else {
			code, err := askForInviteCode()
			if err != nil {
				return err
			}
			options.InviteCode = code
			// Keep the access as soon as there is one: an invite code may
			// work only once, and a second run should not need a second code.
			options.TokenReceived = func(refreshToken string) {
				if err := saveToken(refreshToken); err != nil {
					fmt.Fprintln(os.Stderr, "The access could not be kept for a second run:", err)
				}
			}
		}
	}

	report, err := demodata.Run(ctx, options)
	if options.DryRun {
		if err == nil {
			fmt.Println()
			demodata.Story(os.Stdout, options.Plan)
		}
		return err
	}
	if report.Requests > 0 {
		fmt.Printf("\nThis run made %d requests to Beds24", report.Requests)
		if report.Credits > 0 {
			fmt.Printf(" and used %.1f of the account's 100 credits per five minutes", report.Credits)
		}
		fmt.Println(".")
	}
	if err != nil {
		if report.RefreshToken != "" {
			fmt.Printf("The program's access to the account is kept in %s, so it can be run again without a new invite code.\n", tokenFile)
		}
		return err
	}
	if len(report.Problems) > 0 {
		fmt.Printf("\n%d thing(s) did not work; they are marked PROBLEM above.\n", len(report.Problems))
		fmt.Printf("Fix what can be fixed and run the program again: it only adds what is missing, and it needs no new invite code (its access is kept in %s).\n", tokenFile)
		fmt.Println("To remove that access without running again: go run ./cmd/beds24-demo-data -forget")
		return errors.New("the test account is not ready yet")
	}

	fmt.Println()
	demodata.Story(os.Stdout, options.Plan)
	fmt.Println()
	fmt.Println("The test account is ready.")
	if *keep {
		// For a day of demonstrations: run again between two of them to put
		// the bookings back, without a new invite code each time.
		fmt.Printf("The program's access to the account is kept in %s, as asked. Remove it when the day is over:\n", tokenFile)
		fmt.Println("  go run ./cmd/beds24-demo-data -forget")
		return nil
	}
	return removeAccess(ctx, options, report.RefreshToken)
}

// askForInviteCode reads the invite code from standard input.
func askForInviteCode() (string, error) {
	if code := strings.TrimSpace(os.Getenv("BEDS24_INVITE_CODE")); code != "" {
		return code, nil
	}
	fmt.Print("Paste the invite code from the Beds24 test account and press Enter: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	code := strings.TrimSpace(line)
	if code == "" {
		if err != nil {
			return "", errors.New("no invite code was given")
		}
		return "", errors.New("no invite code was given. Create one in Beds24 under Settings, Marketplace, API")
	}
	return code, nil
}

// removeAccess cancels the program's credential at Beds24 and deletes the
// local copy. Nothing of the program is left in the account afterwards
// except the data it made.
func removeAccess(ctx context.Context, options demodata.Options, refreshToken string) error {
	if refreshToken != "" {
		if err := demodata.Cancel(ctx, options, refreshToken); err != nil && !beds24.IsUnauthorized(err) {
			return fmt.Errorf("the program's access to the account could not be removed at Beds24 (%v). Remove it in Beds24 under Settings, Marketplace, API: the entry is called \"Slip Road demo data\"", err)
		}
	}
	if err := os.Remove(tokenFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fmt.Println("The program's own access to the account has been removed.")
	return nil
}

func readSavedToken() string {
	raw, err := os.ReadFile(tokenFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// saveToken writes the refresh token where only this user can read it.
func saveToken(refreshToken string) error {
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0o700); err != nil {
		return err
	}
	return os.WriteFile(tokenFile, []byte(refreshToken+"\n"), 0o600)
}
