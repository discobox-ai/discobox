package cli

import "github.com/spf13/cobra"

func (a *App) newAdminCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "admin",
		Short: "Manage advanced Discobox configuration",
	}
	cmd.AddCommand(a.newProjectCommand())
	cmd.AddCommand(a.newSandboxCommand())
	cmd.AddCommand(a.newSandboxTerminalsCommand())
	cmd.AddCommand(a.newSandboxExecCommand())
	cmd.AddCommand(a.newSandboxServiceCommand())
	cmd.AddCommand(a.newProviderCommand())
	cmd.AddCommand(a.newPoolCommand())
	cmd.AddCommand(a.newJobCommand())
	cmd.AddCommand(a.newHarnessCommand())
	cmd.AddCommand(a.newSkillsCommand())
	cmd.AddCommand(a.newAdminBindingCommand())
	cmd.AddCommand(a.newAuditCommand())
	cmd.AddCommand(a.newServerCommand())
	cmd.AddCommand(a.newServersCommand())
	cmd.AddCommand(a.newAPICommand())
	cmd.AddCommand(a.newGatewayCommand())
	cmd.AddCommand(a.newSSHKeyCommand())
	cmd.AddCommand(a.newSSHConfigCommand())
	cmd.AddCommand(a.newSSHProxyCommand())
	cmd.AddCommand(a.newConsoleGuardCommand())
	cmd.AddCommand(a.newPeerCommand(), a.newOIDCCommand())
	cmd.AddCommand(a.newIDCommand())
	cmd.AddCommand(a.newWhoAmICommand())
	cmd.AddCommand(a.newUninstallCommand())
	return cmd
}
