package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/adeci/raidho/internal/cli"
	"github.com/adeci/raidho/internal/web"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "serve":
			if err := serve(ctx, os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "raidho serve:", err)
				os.Exit(1)
			}
			return
		case "hash-password":
			if err := hashPassword(ctx, os.Stdin, os.Stdout, os.Stderr); err != nil {
				if errors.Is(err, context.Canceled) {
					os.Exit(130)
				}
				fmt.Fprintln(os.Stderr, "raidho hash-password:", err)
				os.Exit(1)
			}
			return
		}
	}
	os.Exit(cli.Run(ctx, os.Args[1:]))
}

func hashPassword(ctx context.Context, in io.Reader, out, errw io.Writer) error {
	line, err := readPasswordLine(ctx, in, errw)
	if err != nil {
		return err
	}
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		return errors.New("empty password")
	}
	fmt.Fprintln(out, web.HashPassword(password))
	return nil
}

func readPasswordLine(ctx context.Context, in io.Reader, errw io.Writer) (string, error) {
	if f, ok := in.(*os.File); ok {
		if restore, tty := disableEcho(f); tty {
			var once sync.Once
			cleanup := func() {
				once.Do(func() {
					restore()
					fmt.Fprintln(errw)
				})
			}
			defer cleanup()
			fmt.Fprint(errw, "Password: ")
			type result struct {
				line string
				err  error
			}
			ch := make(chan result, 1)
			go func() {
				line, err := bufio.NewReader(f).ReadString('\n')
				ch <- result{line, err}
			}()
			select {
			case <-ctx.Done():
				cleanup()
				return "", ctx.Err()
			case r := <-ch:
				cleanup()
				if r.err != nil && !errors.Is(r.err, io.EOF) {
					return "", fmt.Errorf("read password from stdin: %w", r.err)
				}
				return r.line, nil
			}
		}
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read password from stdin: %w", err)
	}
	return line, nil
}
