package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
)

/*
   Usage:
     restrict tool [toolname]
       Require approval for a specific mcp tool
     restrict tool [servername]
       Require approval for all tools from a mcp server
     unrestrict tool [toolname]
       Remove the approval requirement from a specific mcp tool
     unrestrict tool [servername]
       Remove the approval requirement from all tools of a mcp server
*/

var restrictCmd = &cobra.Command{
	Use:   "restrict",
	Short: "Require approval for MCP tool invocations",
	Long: "Require explicit approval before one or more MCP tools can be invoked.\n" +
		"Restricted tools remain visible and registered, but every invocation waits for an approval decision.\n" +
		"Approvals are delivered via Telegram when the server is configured with a Telegram bot token and approver user ID.",
	Annotations: map[string]string{
		"group": string(subCommandGroupAdvanced),
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

var restrictToolsCmd = &cobra.Command{
	Use:   "tool [name]",
	Args:  cobra.ExactArgs(1),
	Short: "Require approval for one or more MCP tools",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runSetToolRestricted(cmd, args, true)
	},
}

var unrestrictToolsCmd = &cobra.Command{
	Use:   "tool [name]",
	Args:  cobra.ExactArgs(1),
	Short: "Remove the approval requirement from one or more MCP tools",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runSetToolRestricted(cmd, args, false)
	},
}

func init() {
	restrictCmd.AddCommand(restrictToolsCmd)
	rootCmd.AddCommand(restrictCmd)

	unrestrictCmd.AddCommand(unrestrictToolsCmd)
	rootCmd.AddCommand(unrestrictCmd)
}

var unrestrictCmd = &cobra.Command{
	Use:   "unrestrict",
	Short: "Remove the approval requirement from MCP tool invocations",
	Annotations: map[string]string{
		"group": string(subCommandGroupAdvanced),
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

func runSetToolRestricted(cmd *cobra.Command, args []string, restricted bool) error {
	name := args[0]
	tools, err := apiClient.SetToolRestricted(name, restricted)
	if err != nil {
		action := "restrict"
		if !restricted {
			action = "unrestrict"
		}
		return fmt.Errorf("failed to %s %s: %w", action, name, err)
	}
	if len(tools) == 0 {
		cmd.Println("No tools were changed")
		return nil
	}
	if len(tools) == 1 {
		if restricted {
			cmd.Printf("MCP tool '%s' is now restricted; invocations will require approval\n", tools[0])
		} else {
			cmd.Printf("Approval requirement removed from MCP tool '%s'\n", tools[0])
		}
		return nil
	}
	for _, tool := range tools {
		if restricted {
			cmd.Printf("- %s (restricted)\n", tool)
		} else {
			cmd.Printf("- %s (unrestricted)\n", tool)
		}
	}
	return nil
}
