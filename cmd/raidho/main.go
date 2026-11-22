package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/adeci/raidho/internal/cli"
	"github.com/adeci/raidho/internal/web"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "serve":
			if err := serve(ctx, os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "raidho serve:", err)
				os.Exit(1)
			}
			return
		case "hash-password":
			if err := hashPassword(); err != nil {
				fmt.Fprintln(os.Stderr, "raidho hash-password:", err)
				os.Exit(1)
			}
			return
		}
	}
	os.Exit(cli.Run(ctx, os.Args[1:]))
}

func hashPassword() error {
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return fmt.Errorf("read password from stdin: %w", err)
	}
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		return errors.New("empty password")
	}
	fmt.Println(web.HashPassword(password))
	return nil
}
