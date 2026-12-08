package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/kevin-guzman/schemy/internal/config"
	"github.com/kevin-guzman/schemy/internal/dataclone"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func (a *app) cloneCommand() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "clone <profile>",
		Short: "Clone all user-table data between configured environments",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(a.configPath)
			if err != nil {
				return err
			}
			clone, source, target, err := cfg.Clone(args[0])
			if err != nil {
				return err
			}
			if clone.Mode == "replace" && !yes {
				confirmed, err := confirmReplace(cmd, a.out, clone.From, clone.To)
				if err != nil {
					return err
				}
				if !confirmed {
					return fmt.Errorf("clone cancelled")
				}
			}
			fmt.Fprintf(a.out, "Cloning all tables from %s to %s (%s).\n", clone.From, clone.To, clone.Mode)
			total, err := dataclone.Run(cmd.Context(), source.URL, target.URL, clone.Mode, func(schema, table string, rows int64) {
				fmt.Fprintf(a.out, "Cloned %s.%s: %d row(s).\n", schema, table, rows)
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Cloned %d row(s) successfully.\n", total)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Confirm replacement without prompting")
	cmd.AddCommand(a.cloneSetupCommand())
	return cmd
}

func confirmReplace(cmd *cobra.Command, out interface{ Write([]byte) (int, error) }, from, to string) (bool, error) {
	fmt.Fprintf(out, "Replace will delete existing data from all matching user tables in %s.\n", to)
	fmt.Fprintf(out, "Clone all data from %s to %s? [y/N]: ", from, to)
	reader := bufio.NewReader(cmd.InOrStdin())
	answer, err := reader.ReadString('\n')
	if err != nil && len(answer) == 0 {
		return false, fmt.Errorf("read confirmation: %w", err)
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes", nil
}

func (a *app) cloneSetupCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "setup <profile>",
		Short: "Interactively configure an all-tables clone profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !migrationNameRE.MatchString(args[0]) {
				return fmt.Errorf("invalid clone profile name %q; use lowercase letters, digits, and underscores", args[0])
			}
			cfg, err := config.Load(a.configPath)
			if err != nil {
				return err
			}
			if _, exists := cfg.Clones[args[0]]; exists {
				return fmt.Errorf("clone profile %q already exists", args[0])
			}
			names := make([]string, 0, len(cfg.Environments))
			for name := range cfg.Environments {
				names = append(names, name)
			}
			sort.Strings(names)
			if len(names) < 2 {
				return fmt.Errorf("clone setup requires at least two configured environments")
			}
			scanner := bufio.NewScanner(cmd.InOrStdin())
			from, err := selectOption(scanner, a.out, "Source environment", names)
			if err != nil {
				return err
			}
			targets := make([]string, 0, len(names)-1)
			for _, name := range names {
				if name != from {
					targets = append(targets, name)
				}
			}
			to, err := selectOption(scanner, a.out, "Target environment", targets)
			if err != nil {
				return err
			}
			mode, err := selectOption(scanner, a.out, "Clone mode", []string{"replace", "append"})
			if err != nil {
				return err
			}
			if err := addCloneProfile(a.configPath, args[0], config.Clone{
				From: from, To: to, Mode: mode, Tables: config.CloneTables{All: true},
			}); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Configured clone profile %s in %s (all tables).\n", args[0], a.configPath)
			return nil
		},
	}
}

func selectOption(scanner *bufio.Scanner, out interface{ Write([]byte) (int, error) }, label string, options []string) (string, error) {
	fmt.Fprintf(out, "%s:\n", label)
	for i, option := range options {
		fmt.Fprintf(out, "  %d) %s\n", i+1, option)
	}
	fmt.Fprint(out, "Select an option: ")
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return "", fmt.Errorf("read selection: %w", err)
		}
		return "", fmt.Errorf("read selection: input ended")
	}
	selection := strings.TrimSpace(scanner.Text())
	for _, option := range options {
		if selection == option {
			return option, nil
		}
	}
	index, err := strconv.Atoi(selection)
	if err != nil || index < 1 || index > len(options) {
		return "", fmt.Errorf("invalid selection %q", selection)
	}
	return options[index-1], nil
}

func addCloneProfile(path, name string, profile config.Clone) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config %q: %w", path, err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("parse config %q: %w", path, err)
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("config root must be a YAML mapping")
	}
	root := document.Content[0]
	clones := mappingValue(root, "clones")
	if clones == nil {
		clones = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "clones"}, clones)
	}
	if clones.Kind != yaml.MappingNode {
		return fmt.Errorf("config clones must be a YAML mapping")
	}
	if mappingValue(clones, name) != nil {
		return fmt.Errorf("clone profile %q already exists", name)
	}
	var value yaml.Node
	if err := value.Encode(profile); err != nil {
		return fmt.Errorf("encode clone profile: %w", err)
	}
	clones.Content = append(clones.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, &value)

	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(&document); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".schemy-config-*.tmp")
	if err != nil {
		return fmt.Errorf("stage config: %w", err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if info, err := os.Stat(path); err == nil {
		_ = temp.Chmod(info.Mode())
	}
	if _, err := temp.Write(output.Bytes()); err != nil {
		temp.Close()
		return fmt.Errorf("write staged config: %w", err)
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return fmt.Errorf("sync staged config: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close staged config: %w", err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("publish config: %w", err)
	}
	return nil
}

func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}
