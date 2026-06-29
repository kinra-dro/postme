// postme: a terminal "Postman" CLI for HTTP request testing.
//
// One-shot mode: postme <cmd> [args]  -- os.Args dispatched by cobra root.Execute.
// Interactive REPL: postme            -- custom loop, each line -> splitArgs -> root.Execute.
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/fatih/color"
)

const banner = `
╔══════════════════════════════════════════════════════════════╗
║             📮 postme - 命令行 API 测试工具                  ║
╚══════════════════════════════════════════════════════════════╝

输入 help 查看所有命令，输入 exit 退出。
💡 提示: 使用 {{变量名}} 在 URL / headers / body 中引用环境变量
`

func main() {
	// SIGINT / SIGTERM cancels ctx; in-flight HTTP requests and repeat worker pool exit promptly.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	state := LoadState(stateDir())
	root := buildRoot(state)

	// One-shot mode
	if len(os.Args) > 1 {
		root.SetContext(ctx)
		if err := root.Execute(); err != nil {
			color.New(color.FgRed).Fprintf(os.Stderr, "❌ %v\n", err)
			os.Exit(1)
		}
		return
	}

	// REPL
	fmt.Print(banner)
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		fmt.Print("📮 postme> ")
		if !sc.Scan() {
			break
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		args := splitArgs(line)
		if len(args) == 0 {
			continue
		}
		// Reset flags before each execution: cobra stores parsed values on shared pflag.Flag
		// objects, so reusing the same command tree across calls leaks the previous --data /
		// --header values into the next invocation.
		resetFlags(root)
		root.SetArgs(args)
		root.SetContext(ctx)
		if err := root.Execute(); err != nil {
			color.New(color.FgRed).Fprintf(os.Stderr, "❌ %v\n", err)
		}
	}
	color.New(color.FgGreen).Fprintln(os.Stdout, "👋 再见！")
}

// splitArgs tokenizes a single REPL line into argv-style arguments.
// Rules: whitespace separates; single/double quotes preserve spaces;
// inside quotes a backslash escapes the next character.
//
// Cobra only parses os.Args; REPL input must be tokenized here first.
// strings.Fields is NOT a substitute -- it would shred bodies like
// -d '{"a":1}' into multiple tokens.
func splitArgs(input string) []string {
	var args []string
	var cur strings.Builder
	var inSingle, inDouble, escape bool

	flush := func() {
		if cur.Len() > 0 {
			args = append(args, cur.String())
			cur.Reset()
		}
	}
	for _, ch := range input {
		if escape {
			cur.WriteRune(ch)
			escape = false
			continue
		}
		if ch == '\\' && (inSingle || inDouble) {
			escape = true
			continue
		}
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteRune(ch)
			}
		case inDouble:
			if ch == '"' {
				inDouble = false
			} else {
				cur.WriteRune(ch)
			}
		case ch == '\'':
			inSingle = true
		case ch == '"':
			inDouble = true
		case ch == ' ' || ch == '\t':
			flush()
		default:
			cur.WriteRune(ch)
		}
	}
	flush()
	return args
}
