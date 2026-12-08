package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

const DefaultFile = "schemy.yaml"

type Config struct {
	Version            int                    `yaml:"version"`
	DefaultEnvironment string                 `yaml:"default_environment"`
	Environments       map[string]Environment `yaml:"environments"`
	Clones             map[string]Clone       `yaml:"clones"`
	root               string
}

func (c *Config) Root() string { return c.root }

type Environment struct {
	URL          string       `yaml:"url"`
	DevURL       string       `yaml:"dev_url"`
	Schema       Schema       `yaml:"schema"`
	Migrations   Migrations   `yaml:"migrations"`
	HistoryTable string       `yaml:"history_table"`
	PostGenerate PostGenerate `yaml:"post_generate"`
}

type Schema struct {
	Dir                     string   `yaml:"dir"`
	SourceDir               string   `yaml:"source_dir"`
	Sources                 []string `yaml:"sources"`
	DeferFunctionValidation bool     `yaml:"defer_function_validation"`
}

type Migrations struct {
	Dir     string `yaml:"dir"`
	DownDir string `yaml:"down_dir"`
}

type PostGenerate struct {
	Command string `yaml:"command"`
}

type Clone struct {
	From   string      `yaml:"from"`
	To     string      `yaml:"to"`
	Mode   string      `yaml:"mode"`
	Tables CloneTables `yaml:"tables"`
}

type CloneTables struct {
	All bool `yaml:"all"`
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	cfg.root = filepath.Dir(path)
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	if cfg.Version != 1 {
		return nil, fmt.Errorf("unsupported config version %d", cfg.Version)
	}
	if len(cfg.Environments) == 0 {
		return nil, errors.New("config must define at least one environment")
	}
	return &cfg, nil
}

func (c *Config) Environment(name string) (Environment, string, error) {
	if name == "" {
		name = c.DefaultEnvironment
	}
	if name == "" && len(c.Environments) == 1 {
		for n := range c.Environments {
			name = n
		}
	}
	env, ok := c.Environments[name]
	if !ok {
		return Environment{}, "", fmt.Errorf("environment %q is not configured", name)
	}
	env.URL = os.ExpandEnv(env.URL)
	env.DevURL = os.ExpandEnv(env.DevURL)
	if env.HistoryTable == "" {
		env.HistoryTable = "schemy.migrations"
	}
	if env.Migrations.Dir == "" {
		env.Migrations.Dir = "migrations"
	}
	if env.Migrations.DownDir == "" {
		env.Migrations.DownDir = filepath.Join(".schemy", "down")
	}
	env.Migrations.Dir = c.resolve(env.Migrations.Dir)
	env.Migrations.DownDir = c.resolve(env.Migrations.DownDir)
	sourceDir := env.Schema.SourceDir
	if sourceDir == "" {
		sourceDir = env.Schema.Dir
	}
	if sourceDir != "" {
		sourceDir = c.resolve(sourceDir)
		env.Schema.Dir = sourceDir
		env.Schema.SourceDir = sourceDir
	}
	for i, source := range env.Schema.Sources {
		source = strings.TrimPrefix(source, "file://")
		if sourceDir != "" && !filepath.IsAbs(source) {
			env.Schema.Sources[i] = filepath.Join(sourceDir, filepath.Clean(source))
		} else {
			env.Schema.Sources[i] = c.resolve(source)
		}
	}
	return env, name, nil
}

func (c *Config) Clone(name string) (Clone, Environment, Environment, error) {
	clone, ok := c.Clones[name]
	if !ok {
		return Clone{}, Environment{}, Environment{}, fmt.Errorf("clone %q is not configured", name)
	}
	if clone.From == "" || clone.To == "" {
		return Clone{}, Environment{}, Environment{}, fmt.Errorf("clone %q must define from and to environments", name)
	}
	if clone.From == clone.To {
		return Clone{}, Environment{}, Environment{}, fmt.Errorf("clone %q must use different source and target environments", name)
	}
	if clone.Mode == "" {
		clone.Mode = "replace"
	}
	if clone.Mode != "replace" && clone.Mode != "append" {
		return Clone{}, Environment{}, Environment{}, fmt.Errorf("clone %q has unsupported mode %q; use replace or append", name, clone.Mode)
	}
	if !clone.Tables.All {
		return Clone{}, Environment{}, Environment{}, fmt.Errorf("clone %q must set tables.all: true; table selection is not supported yet", name)
	}
	source, _, err := c.Environment(clone.From)
	if err != nil {
		return Clone{}, Environment{}, Environment{}, fmt.Errorf("clone %q source: %w", name, err)
	}
	target, _, err := c.Environment(clone.To)
	if err != nil {
		return Clone{}, Environment{}, Environment{}, fmt.Errorf("clone %q target: %w", name, err)
	}
	if source.URL == "" || target.URL == "" {
		return Clone{}, Environment{}, Environment{}, fmt.Errorf("clone %q source and target environments must define url", name)
	}
	return clone, source, target, nil
}

func (c *Config) resolve(path string) string {
	path = strings.TrimPrefix(path, "file://")
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(c.root, filepath.Clean(path))
}
