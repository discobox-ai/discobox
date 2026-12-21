package cli

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	api "github.com/discobox-ai/discobox/api/gen"
	"github.com/spf13/cobra"
)

func (a *App) newOIDCCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "oidc", Short: "Manage workload identity trust"}
	cmd.AddCommand(a.newOIDCIssuerCommand(), a.newOIDCRuleCommand())
	return cmd
}

func (a *App) newOIDCIssuerCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "issuer", Short: "Manage OIDC issuers"}
	var input api.CreateOIDCIssuerBody
	var label string
	var jwksFile string
	var kind string

	add := &cobra.Command{
		Use: "add URL", Args: cobra.ExactArgs(1),
		Short: "Add a trusted issuer",
		Long: `Add an issuer whose tokens this server accepts.

A "workload" issuer (the default) is a CI system or another service; its rules
say which of its tokens may act in which project. A "people" issuer is an
identity provider people sign in through; it takes no rules, since a project's
admins grant each person a role (discobox admin project member).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if kind != "" {
				input.Kind = api.NewOptCreateOIDCIssuerBodyKind(api.CreateOIDCIssuerBodyKind(kind))
			}
			input.Label = api.NewOptString(label)
			input.URL = args[0]
			if jwksFile != "" {
				data, err := os.ReadFile(jwksFile)
				if err != nil {
					return fmt.Errorf("read JWKS file: %w", err)
				}
				input.Jwks = api.NewOptString(string(data))
			}

			client, err := a.apiClient()
			if err != nil {
				return err
			}
			result, err := client.CreateOidcIssuer(cmd.Context(), &input)
			if err != nil {
				return err
			}
			item, err := expectResponse[api.OIDCIssuer](result)
			if err != nil {
				return err
			}
			if impaired, ok := item.Impaired.Get(); ok && impaired != "" {
				writeWarnings(cmd, []string{impaired})
			}
			if a.output == "json" {
				return writeTerminalSafeJSON(cmd.OutOrStdout(), item)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), item.ID)
			return err
		},
	}
	add.Flags().StringVar(&label, "label", "", "Optional label")
	add.Flags().StringVar(&input.Audience, "audience", "", "Required audience")
	add.Flags().StringSliceVar(&input.Algorithms, "algorithm", nil, "Allowed signing algorithms (default RS256,ES256)")
	add.Flags().StringVar(&jwksFile, "jwks-file", "", "Use a static public JWKS from this file")
	add.Flags().StringVar(&kind, "kind", "", `Whose tokens they are: "workload" (default) or "people"`)
	_ = add.RegisterFlagCompletionFunc("kind", cobra.FixedCompletions([]string{"workload", "people"}, cobra.ShellCompDirectiveNoFileComp))
	_ = add.MarkFlagRequired("audience")

	list := &cobra.Command{
		Use: "ls", Aliases: []string{"list"}, Args: cobra.NoArgs, Short: "List OIDC issuers",
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			result, err := client.ListOidcIssuers(cmd.Context())
			if err != nil {
				return err
			}
			body, err := expectResponse[api.ListOIDCIssuersBody](result)
			if err != nil {
				return err
			}
			if a.quiet {
				return writeResourceIDs(cmd.OutOrStdout(), body.Items, func(item api.OIDCIssuer) string { return item.ID })
			}
			if a.output == "json" {
				return writeTerminalSafeJSON(cmd.OutOrStdout(), body)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tKIND\tURL\tAUDIENCE\tLABEL")
			for _, item := range body.Items {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", item.ID, item.Kind.Or(api.OIDCIssuerKindWorkload), terminalSafe(item.URL), terminalSafe(item.Audience), terminalSafe(item.Label.Or("")))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			for _, item := range body.Items {
				if impaired, ok := item.Impaired.Get(); ok && impaired != "" {
					writeWarnings(cmd, []string{item.URL + ": " + impaired})
				}
			}
			return nil
		},
	}
	a.addQuietFlag(list)
	cmd.AddCommand(add, list, a.newOIDCIssuerUpdateCommand(), &cobra.Command{
		Use: "rm ID", Aliases: []string{"remove", "delete"}, Args: cobra.ExactArgs(1), Short: "Remove an OIDC issuer",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			result, err := client.DeleteOidcIssuer(cmd.Context(), api.DeleteOidcIssuerParams{IssuerId: args[0]})
			if err != nil {
				return err
			}
			return expectNoContent[api.DeleteOidcIssuerNoContent](result)
		},
	})
	return cmd
}

func (a *App) newOIDCIssuerUpdateCommand() *cobra.Command {
	var input api.UpdateOIDCIssuerBody
	var jwksFile, label string
	cmd := &cobra.Command{
		Use: "update ID", Args: cobra.ExactArgs(1),
		Short: "Replace an OIDC issuer's trust settings and keep its rules",
		RunE: func(cmd *cobra.Command, args []string) error {
			input.Label = api.NewOptString(label)
			if jwksFile != "" {
				data, err := os.ReadFile(jwksFile)
				if err != nil {
					return fmt.Errorf("read JWKS file: %w", err)
				}
				input.Jwks = api.NewOptString(string(data))
			}
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			result, err := client.UpdateOidcIssuer(cmd.Context(), &input, api.UpdateOidcIssuerParams{IssuerId: args[0]})
			if err != nil {
				return err
			}
			item, err := expectResponse[api.OIDCIssuer](result)
			if err != nil {
				return err
			}
			if a.output == "json" {
				return writeTerminalSafeJSON(cmd.OutOrStdout(), item)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), item.ID)
			return err
		},
	}
	cmd.Flags().StringVar(&input.Audience, "audience", "", "Required audience")
	cmd.Flags().StringSliceVar(&input.Algorithms, "algorithm", nil, "Allowed signing algorithms (default RS256,ES256)")
	cmd.Flags().StringVar(&jwksFile, "jwks-file", "", "Use a static public JWKS from this file (omit to use discovery)")
	cmd.Flags().StringVar(&label, "label", "", "Optional label")
	_ = cmd.MarkFlagRequired("audience")
	return cmd
}

func (a *App) newOIDCRuleCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "rule", Short: "Manage OIDC rules"}
	var input api.CreateOIDCRuleBody
	var label string
	var claims []string

	add := &cobra.Command{
		Use: "add ISSUER_ID PROJECT_ID", Args: cobra.ExactArgs(2),
		Short: "Add a trusted workload rule",
		RunE: func(cmd *cobra.Command, args []string) error {
			input.Label = api.NewOptString(label)
			input.IssuerId, input.ProjectId = args[0], args[1]
			input.Claims = make(api.CreateOIDCRuleBodyClaims, len(claims))
			for _, claim := range claims {
				name, value, ok := strings.Cut(claim, "=")
				if !ok || strings.TrimSpace(name) == "" {
					return fmt.Errorf("invalid claim %q, expected name=value", claim)
				}
				if _, exists := input.Claims[name]; exists {
					return fmt.Errorf("claim %q is specified twice", name)
				}
				input.Claims[name] = value
			}

			client, err := a.apiClient()
			if err != nil {
				return err
			}
			result, err := client.CreateOidcRule(cmd.Context(), &input)
			if err != nil {
				return err
			}
			item, err := expectResponse[api.OIDCRule](result)
			if err != nil {
				return err
			}
			if a.output == "json" {
				return writeTerminalSafeJSON(cmd.OutOrStdout(), item)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), item.ID)
			return err
		},
	}
	add.Flags().StringVar(&label, "label", "", "Optional label")
	add.Flags().StringArrayVar(&claims, "claim", nil, "Required claim match as name=value, repeatable")
	_ = add.MarkFlagRequired("claim")

	list := &cobra.Command{
		Use: "ls", Aliases: []string{"list"}, Args: cobra.NoArgs, Short: "List OIDC rules",
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			result, err := client.ListOidcRules(cmd.Context())
			if err != nil {
				return err
			}
			body, err := expectResponse[api.ListOIDCRulesBody](result)
			if err != nil {
				return err
			}
			if a.quiet {
				return writeResourceIDs(cmd.OutOrStdout(), body.Items, func(item api.OIDCRule) string { return item.ID })
			}
			if a.output == "json" {
				return writeTerminalSafeJSON(cmd.OutOrStdout(), body)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tISSUER\tPROJECT\tLABEL")
			for _, item := range body.Items {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", item.ID, item.IssuerId, item.ProjectId, terminalSafe(item.Label.Or("")))
			}
			return tw.Flush()
		},
	}
	a.addQuietFlag(list)
	cmd.AddCommand(add, list, &cobra.Command{
		Use: "rm ID", Aliases: []string{"remove", "delete"}, Args: cobra.ExactArgs(1), Short: "Remove an OIDC rule",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			result, err := client.DeleteOidcRule(cmd.Context(), api.DeleteOidcRuleParams{RuleId: args[0]})
			if err != nil {
				return err
			}
			return expectNoContent[api.DeleteOidcRuleNoContent](result)
		},
	})
	return cmd
}
