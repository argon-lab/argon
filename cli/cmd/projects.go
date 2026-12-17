package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
)

var projectsCmd = &cobra.Command{
	Use:   "projects",
	Short: "Create, list and delete projects",
	Long:  `Create, list and delete Argon projects. Each project starts with a main branch.`,
}

var projectsCreateCmd = &cobra.Command{
	Use:   "create [project-name]",
	Short: "Create a new project with time travel",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect to system: %w", err)
		}

		projectName := args[0]
		project, err := services.Projects.CreateProject(projectName)
		if err != nil {
			return fmt.Errorf("failed to create project: %w", err)
		}

		if jsonOutput(cmd) {
			return writeJSON(cmd, map[string]any{"project": project})
		}

		fmt.Printf("✅ Created project '%s'\n", project.Name)
		fmt.Printf("   Project ID: %s\n", project.ID)
		fmt.Printf("   Main branch: main\n")
		fmt.Println()
		fmt.Println("Next steps:")
		fmt.Printf("  argon branches list --project %s\n", project.Name)
		fmt.Printf("  argon time-travel info --project %s\n", project.Name)

		return nil
	},
}

var projectsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all projects",
	RunE: func(cmd *cobra.Command, args []string) error {
		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect to system: %w", err)
		}

		projects, err := services.Projects.ListProjects()
		if err != nil {
			return fmt.Errorf("failed to list projects: %w", err)
		}

		if jsonOutput(cmd) {
			return writeJSON(cmd, map[string]any{"projects": nonNilSlice(projects)})
		}
		if len(projects) == 0 {
			fmt.Println("No projects found.")
			fmt.Println()
			fmt.Println("Create your first project with time travel:")
			fmt.Println("  argon projects create my-project")
			return nil
		}

		fmt.Printf("Found %d project(s):\n\n", len(projects))
		for _, project := range projects {
			fmt.Printf("📁 %s\n", project.Name)
			fmt.Printf("   ID: %s\n", project.ID)
			fmt.Printf("   Created: %s\n", formatTableTime(project.CreatedAt))
			fmt.Println()
		}

		return nil
	},
}

var projectsDeleteCmd = &cobra.Command{
	Use:   "delete <project-name>",
	Short: "Delete a project and its branches",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		services, err := newCommandServices(cmd)
		if err != nil {
			return fmt.Errorf("failed to connect to system: %w", err)
		}
		project, err := services.Projects.GetProjectByName(args[0])
		if err != nil {
			return fmt.Errorf("cannot open project %q: %w", args[0], err)
		}
		// Like source detach, deletion is confirmed with --yes rather than
		// a prompt, so scripts and --output json never wait on stdin.
		if confirmed, _ := cmd.Flags().GetBool("yes"); !confirmed {
			return fmt.Errorf("pass --yes to confirm deleting project %q", project.Name)
		}
		if err := services.Projects.DeleteProject(project.ID); err != nil {
			return fmt.Errorf("failed to delete project %q: %w", project.Name, err)
		}
		if jsonOutput(cmd) {
			return writeJSON(cmd, map[string]any{"deleted": project.Name})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Deleted project %q\n", project.Name)
		return nil
	},
}

func init() {
	// Add subcommands
	projectsCmd.AddCommand(projectsCreateCmd)
	projectsCmd.AddCommand(projectsListCmd)
	projectsDeleteCmd.Flags().Bool("yes", false, "Confirm permanent project deletion")
	projectsCmd.AddCommand(projectsDeleteCmd)

	// Add to root command
	rootCmd.AddCommand(projectsCmd)
}
