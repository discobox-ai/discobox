package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/discobox-ai/discobox/pkg/migratedatabase"
	"github.com/discobox-ai/discobox/pkg/serverstage"
)

func (a *App) newServerMigrateDatabaseCommand() *cobra.Command {
	var (
		target     string
		replace    bool
		configFile string
	)
	cmd := &cobra.Command{
		Use:   "migrate-database --to postgres://...",
		Short: "Copy a stopped server's SQLite database into PostgreSQL",
		Long: `Copy the local server's SQLite database into an empty PostgreSQL database,
once, so the server can run on PostgreSQL with everything it had.

Stop the server first ("discobox admin server shutdown --wait"): the command
refuses while one runs on the data directory, and no server starts while it
copies. It reads the server's configuration as the server does (--config-file
or ` + ServerConfigFileEnv + `), and runs the server this build resolves.

The SQLite file is never written. A snapshot of it is brought to this
release's schema by the server's own migrations, so a database any release
wrote can be moved. Then, in one PostgreSQL transaction, the schema is made,
every table is copied in foreign-key order with its rows as stored (IDs,
timestamps to the microsecond, event sequences, and sealed values byte for
byte), each table's row count is compared, and every sealed value is opened
with the configured encryption provider. Nothing is committed unless all of
that succeeds, so a failure leaves the target as it was.

A target that holds any table is refused; --replace drops every table in its
schema first.

At the end the command prints each table's row count in both databases and
the databaseDsn and databaseDriver settings to switch the server to
PostgreSQL. Keep the encryption settings as they are. The SQLite file stays
where it is as the way back: remove the two settings to run on it again,
without what was written to PostgreSQL since.

The DSN's password may be left out of --to and given as PGPASSWORD instead,
which other users of the machine cannot read from the process list.`,
		Example: `  discobox admin server shutdown --wait
  PGPASSWORD=... discobox admin server migrate-database --to 'postgres://discobox@db.internal:5432/discobox?sslmode=require'`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if target == "" {
				return errors.New("--to is required: the postgres:// DSN of the database to copy into")
			}
			progress := a.serverStartupLine()
			server, err := a.resolveServer(cmd.Context(), func(report serverstage.Progress) {
				progress.set(serverStageText(report))
			})
			progress.clear()
			if err != nil {
				return err
			}
			path, err := a.serverResolver(nil).runPath(server)
			if err != nil {
				return err
			}
			if err := requireServerCapability(cmd.Context(), path, os.Environ(), migratedatabase.Capability); err != nil {
				return err
			}
			// The DSN goes by the environment, never an argument of the
			// server's, which every user of the machine could read.
			env := []string{migratedatabase.TargetEnv + "=" + target}
			if cmd.Flags().Changed("config-file") {
				if configFile != "" {
					if configFile, err = filepath.Abs(configFile); err != nil {
						return fmt.Errorf("--config-file: %w", err)
					}
				}
				env = append(env, ServerConfigFileEnv+"="+configFile)
			}
			args := []string{migratedatabase.Command}
			if replace {
				args = append(args, "--replace")
			}
			return runServerProcess(cmd, path, env, args...)
		},
	}
	cmd.Flags().StringVar(&target, "to", "", "The PostgreSQL database to copy into, as a postgres:// DSN")
	cmd.Flags().BoolVar(&replace, "replace", false, "Drop every table the target's schema holds before copying")
	cmd.Flags().StringVar(&configFile, "config-file", "",
		"Configuration file the server reads; empty reads none (also "+ServerConfigFileEnv+")")
	return cmd
}

// requireServerCapability fails unless the server binary at path, run with
// env, says it has capability. A server from before a subcommand takes it as
// a request to start serving, so the question is asked first, in the form
// every server answers without starting. Uninstall's offline teardown and
// migrate-database both ask it.
func requireServerCapability(ctx context.Context, path string, env []string, capability string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	//nolint:gosec // The path is the resolved server binary; see serverResolver.
	check := exec.CommandContext(ctx, path, "--version", "--capabilities")
	var out bytes.Buffer
	check.Stdout = &out
	check.Env = env
	if err := check.Run(); err != nil || !slices.Contains(strings.Fields(out.String()), capability) {
		return fmt.Errorf("the server %s cannot do this; it needs a release that can (%s)", path, capability)
	}
	return nil
}
