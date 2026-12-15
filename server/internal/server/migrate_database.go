package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"text/tabwriter"

	"gorm.io/gorm"

	"github.com/discobox-ai/x/gormdb"

	"github.com/discobox-ai/discobox/internal/filelock"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/irohd"
	"github.com/discobox-ai/discobox/server/internal/sshd"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// MigrateDatabase moves the configured SQLite database into the PostgreSQL
// database at target (ADR 26-12-09-704). It holds the data directory's lock
// throughout, so it refuses while a server runs and no server starts while it
// copies, never writes the SQLite file, and commits nothing unless every
// table's rows arrived and the configured encryption provider opens every
// sealed value in the copy. It then writes the per-table counts and the
// configuration change to out.
func MigrateDatabase(ctx context.Context, target string, replace bool, out io.Writer) error {
	if gormdb.DetectDriver(target) != gormdb.DriverPostgres {
		return errors.New("the target database must be given as a postgres:// or postgresql:// DSN")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return err
	}
	path, err := database.SQLiteFile(cfg.DatabaseDriver, cfg.DatabaseDSN)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("the server's SQLite database was not found")
	}
	if err != nil {
		return fmt.Errorf("the server's database is not a SQLite file to migrate from: %w", err)
	}
	// Unlike the serving process, never evict an incumbent.
	lock, err := filelock.TryAcquire(filepath.Join(dataDir, singletonLockName))
	if err != nil {
		return fmt.Errorf("the server must be stopped to migrate its database (discobox admin server shutdown --wait): %w", err)
	}
	defer func() { _ = lock.Release() }()

	shownTarget, _ := redactDSN(target)
	fmt.Fprintf(out, "Copying %s into %s\n", path, shownTarget)
	var sealed sealedReport
	counts, err := database.MoveToPostgres(ctx, database.MoveConfig{
		Source:  path,
		Scratch: dataDir,
		Target:  target,
		Replace: replace,
		Check: func(ctx context.Context, tx *gorm.DB) error {
			keyring, err := encryption.New(ctx, cfg.Encryption, store.NewEncryptionKeys(tx, tx))
			if err != nil {
				return err
			}
			defer keyring.Close()
			sealed, err = checkSealedValues(ctx, tx, keyring)
			if err != nil {
				return fmt.Errorf("the copy's sealed values do not open with the configured encryption provider: %w", err)
			}
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("%w; nothing was committed to the target, and the SQLite database is unchanged", err)
	}

	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "TABLE\tSQLITE\tPOSTGRES")
	for _, c := range counts {
		fmt.Fprintf(w, "%s\t%d\t%d\n", c.Table, c.Source, c.Target)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(out, "\nDone: %d tables copied. %s\n", len(counts), sealed)
	shown, hidden := redactDSN(target)
	fmt.Fprintf(out, `
To run the server on PostgreSQL, set in its configuration (server.yaml):

  databaseDsn: %s
  databaseDriver: postgres

or DATABASE_DSN and DATABASE_DRIVER in its environment, then start it.
`, shown)
	if hidden {
		fmt.Fprintln(out, "The DSN's password is hidden above: put it back in its place, or give it\nto the server as PGPASSWORD in its environment.")
	} else {
		fmt.Fprintln(out, "If you gave the password as PGPASSWORD, the server needs it in its\nenvironment too.")
	}
	fmt.Fprintf(out, `Keep the encryption settings as they are: the copied values are sealed with
them.

The SQLite database at %s is left as it was. It is the way back:
remove the two settings to run on it again. Whatever the server writes to
PostgreSQL after the switch is not in it.
`, path)
	return nil
}

// redactDSN hides a DSN's password, in its user part or as a password
// parameter, which is not this command's to print; hidden says it hid one.
// A DSN that is not a postgres:// URL, such as the keyword form, is not
// printed at all.
func redactDSN(dsn string) (shown string, hidden bool) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "<the target DSN>", true
	}
	if _, ok := u.User.Password(); ok {
		u.User = url.UserPassword(u.User.Username(), "xxxxx")
		hidden = true
	}
	if q := u.Query(); q.Has("password") {
		q.Set("password", "xxxxx")
		u.RawQuery = q.Encode()
		hidden = true
	}
	return u.String(), hidden
}

// sealedReport is what checkSealedValues opened.
type sealedReport struct {
	store.SealedCheck
	// keys counts the server's private keys found, keysSealed those of them
	// stored sealed.
	keys, keysSealed int
}

func (r sealedReport) String() string {
	text := fmt.Sprintf("%d sealed values and %d of the server's %d private keys open with the configured encryption provider.", r.Sealed, r.keysSealed, r.keys)
	if unsealed := r.Unsealed + r.keys - r.keysSealed; unsealed > 0 {
		text += fmt.Sprintf(" %d values are stored unsealed, as a server with no encryption.provider keeps them.", unsealed)
	}
	return text
}

// checkSealedValues opens, writing nothing, every sealed value db holds and
// the server's private keys, each by its owner, with keyring (ADR
// 26-12-09-704 §4).
func checkSealedValues(ctx context.Context, db *gorm.DB, keyring *encryption.Keyring) (sealedReport, error) {
	st := store.New(db, db, store.WithKeyring(keyring))
	var report sealedReport
	var err error
	if report.SealedCheck, err = st.CheckSealed(ctx); err != nil {
		return report, err
	}
	for _, check := range []func() (bool, bool, error){
		func() (bool, bool, error) { return irohd.CheckEndpointKey(ctx, st, keyring) },
		func() (bool, bool, error) { return sshd.CheckHostKey(ctx, st, keyring) },
		func() (bool, bool, error) { return poolagentauth.NewManager(st, keyring).CheckIssuerKey(ctx) },
	} {
		found, sealed, err := check()
		if err != nil {
			return report, err
		}
		if found {
			report.keys++
		}
		if sealed {
			report.keysSealed++
		}
	}
	return report, nil
}
