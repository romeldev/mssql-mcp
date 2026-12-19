package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/romeldev/mssql-mcp/internal/config"
	"github.com/romeldev/mssql-mcp/internal/mcpserver"
	"github.com/romeldev/mssql-mcp/internal/mssql"
	"github.com/romeldev/mssql-mcp/internal/tools"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	configFlag := flag.String("config", "", "path to config.json (overrides MSSQL_MCP_CONFIG and the default config path)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintf(out, "mssql-mcp %s - MCP stdio server for Microsoft SQL Server\n\nUsage:\n  mssql-mcp [--config path] [--version]\n\nOptions:\n", version)
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "mssql-mcp: unexpected argument %q\n", flag.Arg(0))
		flag.Usage()
		return 2
	}
	if *showVersion {
		fmt.Printf("mssql-mcp %s\n", version)
		return 0
	}

	configPath, err := config.ResolvePath(*configFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mssql-mcp: %v\n", err)
		return 1
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mssql-mcp: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store := mssql.NewStore(cfg)
	service := tools.NewService(cfg, store)
	defer func() {
		if err := service.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "mssql-mcp: %v\n", err)
		}
	}()

	server := mcpserver.New(service, version, os.Stderr)
	if err := server.Serve(ctx, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "mssql-mcp: %v\n", err)
		return 1
	}
	return 0
}
