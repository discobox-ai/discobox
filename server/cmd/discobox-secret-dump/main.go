// Command discobox-secret-dump is a development tool that prints a stored
// secret's plaintext value. It exists to inspect secret material that the API
// deliberately never returns, so it must only ever be run by an operator with
// direct access to the database and the encryption provider.
//
// It resolves the database DSN and the encryption settings exactly as
// discobox-server does (including a local .discobox-server.env file), opens
// the database read-only without migrating it, looks the secret up by ID, and
// decrypts it through the same store logic the server uses.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/secretroute"

	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	jsonOut := flag.Bool("json", false, "print the full SecretValue as JSON instead of only populated fields")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage: %s [--json] <secret-id>\n\n", os.Args[0])
		fmt.Fprintln(flag.CommandLine.Output(),
			"Prints a stored secret's decrypted value. Reads DATABASE_DSN and\n"+
				"the encryption settings (and "+endpoint.ServerEnvFile+") the same way\n"+
				"discobox-server does.\n"+
				"The secret ID may be a full ID or a unique prefix.")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		return errors.New("exactly one secret ID argument is required")
	}
	secretID := strings.TrimSpace(flag.Arg(0))
	if secretID == "" {
		return errors.New("secret ID must not be empty")
	}

	// Match discobox-server: pick up a local env file, then load config from
	// the environment so the DSN and encryption key resolve identically.
	endpoint.LoadServerEnvFile()
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	db, err := database.New(database.Config{
		Driver:  cfg.DatabaseDriver,
		DSN:     cfg.DatabaseDSN,
		ReadDSN: cfg.DatabaseReadDSN,
	})
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	secret, err := findSecret(ctx, db.Read, secretID)
	if err != nil {
		return err
	}

	// The same keyring the server builds from the same configuration
	// (ADR 26-11-02-902 §6). It only reads: a project without a data key has
	// nothing sealed to open.
	keyring, err := encryption.New(ctx, cfg.Encryption, store.NewEncryptionKeys(db.Write, db.CurrentRead()))
	if err != nil {
		return fmt.Errorf("initialize encryption: %w", err)
	}
	defer keyring.Close()

	// Reuse the server's own decrypt-and-deserialize path so the field a
	// value is bound to stays in sync with how it was sealed. Open reads a
	// value stored unsealed, or by an earlier release, too.
	appStore := store.New(db.Write, db.Read, store.WithKeyring(keyring))
	value, err := appStore.OpenSecretValue(ctx, secret)
	if err != nil {
		return fmt.Errorf("decrypt secret %s: %w", secret.ID, err)
	}
	if value == nil {
		return fmt.Errorf("secret %s has no stored value", secret.ID)
	}

	fmt.Fprintf(os.Stderr, "secret %s  project=%s  name=%q  type=%s  routes=%s\n",
		secret.ID, secret.ProjectID, secret.Name, secret.Type, dumpRoutes(secret.Routes))

	if *jsonOut {
		// Emitting the plaintext secret is this tool's entire purpose.
		out, err := json.MarshalIndent(value, "", "  ") //nolint:gosec // G117: intentional secret dump
		if err != nil {
			return err
		}
		fmt.Println(string(out))
		return nil
	}
	printValue(secret.Type, value)
	return nil
}

// findSecret looks a secret up by exact ID, falling back to a unique prefix
// match so operators can pass a shortened ID. Deletes are hard (ADR 0010), so
// a deleted secret is not found.
func findSecret(ctx context.Context, read *gorm.DB, idOrPrefix string) (*model.Secret, error) {
	var secret model.Secret
	err := read.WithContext(ctx).Where("id = ?", idOrPrefix).First(&secret).Error
	if err == nil {
		return &secret, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("query secret: %w", err)
	}

	var matches []model.Secret
	if err := read.WithContext(ctx).Where("id LIKE ?", idOrPrefix+"%").Limit(2).Find(&matches).Error; err != nil {
		return nil, fmt.Errorf("query secret by prefix: %w", err)
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("no secret found with ID or prefix %q", idOrPrefix)
	case 1:
		return &matches[0], nil
	default:
		return nil, fmt.Errorf("secret ID prefix %q is ambiguous; use the full ID", idOrPrefix)
	}
}

// printValue writes only the fields relevant to the secret's type. Each value
// is printed on its own line, unquoted, so it can be piped or copied verbatim.
func printValue(_ string, v *model.SecretValue) {
	// One opaque string, whatever the type: an OAuth secret's refresh material
	// is server-side only and is not what this tool is for.
	if v.Token != "" {
		fmt.Printf("token: %s\n", v.Token)
	}
}

// dumpRoutes writes a secret's routes the way a person writes them.
func dumpRoutes(routes []model.SecretRoute) string {
	parts := make([]string, 0, len(routes))
	for _, route := range routes {
		parts = append(parts, secretroute.Format(route))
	}
	return strings.Join(parts, "; ")
}
