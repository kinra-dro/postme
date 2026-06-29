package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// buildRoot constructs the full command tree. Every command in the program hangs off this tree.
//
// Important conventions:
//   - SilenceUsage=true: don't dump the full usage on error, keeps the REPL experience cleaner.
//   - SilenceErrors=true: we print errors ourselves in red; cobra's default would add an extra "Error: ..." line.
//   - Commands receive a cancellation signal via cmd.Context(), injected from main.
func buildRoot(state *State) *cobra.Command {
	root := &cobra.Command{
		Use:           "postme",
		Short:         "终端版 Postman - 命令行 API 测试工具",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.AddCommand(httpVerbCmds(state)...)
	root.AddCommand(envCmds(state)...)
	root.AddCommand(templateCmds(state)...)
	root.AddCommand(collectionCmds(state)...)
	root.AddCommand(historyCmds(state)...)
	root.AddCommand(miscCmds(state)...)

	return root
}

// ---------- HTTP verbs ----------

// httpVerbCmds builds one cobra subcommand per verb.
//
// Argument shape:
//
//	postme <verb> <url> [-h '{"K":"V",...}'] [-d body] [-t 30s]
//
// Headers are a single JSON object passed via -h; the keys are header names,
// the values must be strings. This is intentionally not curl-style multi-flag
// or httpie-style positional: programmers know JSON, and this format pastes
// cleanly into scripts.
func httpVerbCmds(state *State) []*cobra.Command {
	verbs := []string{"GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS"}
	cmds := make([]*cobra.Command, 0, len(verbs))
	for _, v := range verbs {
		method := v // capture
		cmd := &cobra.Command{
			Use:   strings.ToLower(method) + " <url>",
			Short: "发送 " + method + " 请求",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				headersJSON, _ := cmd.Flags().GetString("headers")
				data, _ := cmd.Flags().GetString("data")
				timeout, _ := cmd.Flags().GetString("timeout")

				req, err := buildRequest(buildRequestInput{
					Method:      method,
					URL:         args[0],
					HeadersJSON: headersJSON,
					Data:        data,
					Timeout:     timeout,
					HadHeaders:  cmd.Flags().Changed("headers"),
					HadBody:     cmd.Flags().Changed("data"),
					HadTimeout:  cmd.Flags().Changed("timeout"),
					Current:     state.Current,
				})
				if err != nil {
					return err
				}
				state.Current = req
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "⏳ 发送 %s 请求到 %s ...\n", req.Method, req.URL)
				return executeAndRender(cmd.Context(), out, state, req, true)
			},
		}

		// Cobra would normally register --help with shorthand -h, but we want -h
		// for the headers JSON. Pre-register --help with no shorthand so cobra's
		// InitDefaultHelpFlag sees it as already set and skips its auto-registration.
		cmd.Flags().Bool("help", false, "help for "+cmd.Name())
		cmd.Flags().StringP("headers", "h", "", `请求头 JSON 对象，例如 -h '{"Authorization":"Bearer x","X-Trace":"1"}'`)
		cmd.Flags().StringP("data", "d", "", "请求体")
		cmd.Flags().StringP("timeout", "t", "", "请求超时 (例如 30s, 1m, 500ms; 默认 30s)")
		cmds = append(cmds, cmd)
	}
	return cmds
}

// buildRequestInput is the bundle of args + flags + sticky template that
// buildRequest consumes. A struct keeps the call site readable.
type buildRequestInput struct {
	Method      string
	URL         string
	HeadersJSON string // -h value (JSON object, string values)
	Data        string // -d value
	Timeout     string // -t value (Go duration string)
	HadHeaders  bool
	HadBody     bool
	HadTimeout  bool
	Current     Request
}

// buildRequest assembles a Request from the parsed inputs and applies the
// sticky-template inheritance rule: if a flag was not supplied, fall back
// to the corresponding field on Current.
func buildRequest(in buildRequestInput) (Request, error) {
	var headers map[string]string
	if in.HadHeaders {
		h, err := parseHeadersJSON(in.HeadersJSON)
		if err != nil {
			return Request{}, err
		}
		headers = h
	} else {
		// Sticky: inherit the current template's headers as-is.
		headers = make(map[string]string, len(in.Current.Headers))
		for k, v := range in.Current.Headers {
			headers[k] = v
		}
	}

	body, bodyType := "", "none"
	if in.HadBody {
		body = in.Data
		bodyType = detectBodyType(in.Data)
	} else if in.Current.Body != "" {
		body = in.Current.Body
		bodyType = in.Current.ContentType
	}

	// Validate timeout up-front so the error surfaces during arg parsing,
	// not deep inside doRequest after sticky inheritance has been applied.
	timeout := in.Current.Timeout
	if in.HadTimeout {
		if _, err := resolveTimeout(in.Timeout); err != nil {
			return Request{}, err
		}
		timeout = in.Timeout
	}

	return Request{
		Method: in.Method, URL: in.URL, Headers: headers,
		Body: body, ContentType: bodyType,
		Timeout: timeout,
	}, nil
}

// parseHeadersJSON decodes the -h value as a JSON object whose values are all
// strings. Empty input returns an empty map (clears stickiness).
//
// We decode to map[string]any (not map[string]string) so that null /
// numeric / boolean values are rejected explicitly instead of silently
// becoming "" / "0" / "false".
func parseHeadersJSON(s string) (map[string]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return map[string]string{}, nil
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf(`-h 需要 JSON 对象，例如 '{"K":"V"}'；解析错误: %v`, err)
	}
	headers := make(map[string]string, len(raw))
	for k, v := range raw {
		str, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf(`-h 请求头 %q 的值必须是字符串: %v`, k, v)
		}
		headers[k] = str
	}
	return headers, nil
}

// executeAndRender sends the request, optionally records history, and renders the response.
func executeAndRender(ctx context.Context, out io.Writer, state *State, req Request, recordHistory bool) error {
	res, err := doRequest(ctx, req, state.Env)
	if err != nil {
		// doRequest already returns a translated, user-friendly message; pass it through.
		return err
	}
	defer res.Response.Body.Close()

	body, err := readBody(res.Response)
	if err != nil {
		return fmt.Errorf("读取响应失败: %w", err)
	}
	if recordHistory {
		state.AddHistory(HistoryEntry{
			Request:    req,
			StatusCode: res.Response.StatusCode,
			ElapsedMs:  res.ElapsedMs,
			Timestamp:  time.Now().Format(time.RFC3339),
		})
	}
	renderResponse(out, res.Response, body, res.ElapsedMs, state.FormatMode)
	return nil
}

func detectBodyType(data string) string {
	trimmed := strings.TrimSpace(data)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var tmp any
		if json.Unmarshal([]byte(data), &tmp) == nil {
			return "json"
		}
	}
	if strings.Contains(data, "=") && strings.Contains(data, "&") {
		return "form"
	}
	return "raw"
}

// ---------- env ----------

func envCmds(state *State) []*cobra.Command {
	setCmd := &cobra.Command{
		Use:   "set <key>=<value>",
		Short: "设置环境变量",
		Args:  minArgs(1, "请提供 key=value 格式"),
		RunE: func(cmd *cobra.Command, args []string) error {
			parts := strings.SplitN(args[0], "=", 2)
			if len(parts) != 2 {
				return errors.New("请使用 key=value 格式")
			}
			k, v := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
			if k == "" {
				return errors.New("key 不能为空")
			}
			state.Env[k] = v
			state.saveEnv()
			color.New(color.FgGreen).Fprintf(cmd.OutOrStdout(), "✅ 设置环境变量: %s = %s\n", k, v)
			return nil
		},
	}

	unsetCmd := &cobra.Command{
		Use:   "unset <key>",
		Short: "删除环境变量",
		Args:  minArgs(1, "请提供要删除的变量名"),
		RunE: func(cmd *cobra.Command, args []string) error {
			k := args[0]
			out := cmd.OutOrStdout()
			if _, ok := state.Env[k]; !ok {
				color.New(color.FgYellow).Fprintf(out, "⚠️  环境变量不存在: %s\n", k)
				return nil
			}
			delete(state.Env, k)
			state.saveEnv()
			color.New(color.FgGreen).Fprintf(out, "✅ 已删除环境变量: %s\n", k)
			return nil
		},
	}

	// env command group: env list / env load / env save. Bare `env` defaults to list.
	envCmd := &cobra.Command{
		Use:   "env",
		Short: "查看 / 导入 / 导出环境变量",
	}
	envList := &cobra.Command{
		Use:   "list",
		Short: "列出所有环境变量",
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if len(state.Env) == 0 {
				color.New(color.FgHiBlack).Fprintln(out, "没有设置任何环境变量")
				return nil
			}
			fmt.Fprintln(out, "🌍 环境变量:")
			for k, v := range state.Env {
				fmt.Fprintf(out, "  %s = %s\n", color.YellowString(k), v)
			}
			return nil
		},
	}
	envLoad := &cobra.Command{
		Use:   "load <file>",
		Short: "从 JSON 文件加载并合并环境变量",
		Args:  minArgs(1, "请指定文件路径"),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := os.ReadFile(args[0])
			if err != nil {
				return fmt.Errorf("读取文件失败: %w", err)
			}
			var loaded map[string]string
			if err := json.Unmarshal(data, &loaded); err != nil {
				return fmt.Errorf("JSON 解析失败: %w", err)
			}
			for k, v := range loaded {
				state.Env[k] = v
			}
			state.saveEnv()
			color.New(color.FgGreen).Fprintf(cmd.OutOrStdout(),
				"✅ 从 %s 加载了 %d 个环境变量\n", args[0], len(loaded))
			return nil
		},
	}
	envSave := &cobra.Command{
		Use:   "save <file>",
		Short: "把环境变量导出到 JSON 文件",
		Args:  minArgs(1, "请指定文件路径"),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := json.MarshalIndent(state.Env, "", "  ")
			if err != nil {
				return err
			}
			if err := os.WriteFile(args[0], data, 0o644); err != nil {
				return fmt.Errorf("保存失败: %w", err)
			}
			color.New(color.FgGreen).Fprintf(cmd.OutOrStdout(),
				"✅ 环境变量已保存到 %s\n", args[0])
			return nil
		},
	}
	envCmd.AddCommand(envList, envLoad, envSave)
	envCmd.RunE = envList.RunE // default to list when no subcommand is given

	return []*cobra.Command{setCmd, unsetCmd, envCmd}
}

// ---------- Request template (header/body) ----------

func templateCmds(state *State) []*cobra.Command {
	headerCmd := &cobra.Command{
		Use:   "header <key> <value...>",
		Short: "设置当前模板的一个请求头",
		Args:  minArgs(2, "请提供 key 和 value"),
		RunE: func(cmd *cobra.Command, args []string) error {
			k := args[0]
			v := strings.Join(args[1:], " ")
			if k == "" || v == "" {
				return errors.New("key 和 value 都不能为空")
			}
			if state.Current.Headers == nil {
				state.Current.Headers = map[string]string{}
			}
			state.Current.Headers[k] = v
			color.New(color.FgGreen).Fprintf(cmd.OutOrStdout(), "✅ 设置请求头: %s = %s\n", k, v)
			return nil
		},
	}

	headersCmd := &cobra.Command{
		Use:   "headers",
		Short: "显示当前模板的所有请求头",
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if len(state.Current.Headers) == 0 {
				color.New(color.FgHiBlack).Fprintln(out, "当前没有设置请求头")
				return nil
			}
			fmt.Fprintln(out, "📋 当前请求头:")
			for k, v := range state.Current.Headers {
				fmt.Fprintf(out, "  %s: %s\n", color.YellowString(k), v)
			}
			return nil
		},
	}

	clearHeadersCmd := &cobra.Command{
		Use:   "clearheaders",
		Short: "清除当前模板的所有请求头",
		RunE: func(cmd *cobra.Command, args []string) error {
			state.Current.Headers = map[string]string{}
			color.New(color.FgGreen).Fprintln(cmd.OutOrStdout(), "✅ 已清除所有请求头")
			return nil
		},
	}

	bodyCmd := &cobra.Command{
		Use:   "body <json|form|raw> <data...>",
		Short: "设置当前模板的请求体",
		Args:  minArgs(2, "请指定类型和数据"),
		RunE: func(cmd *cobra.Command, args []string) error {
			bt := strings.ToLower(args[0])
			if bt != "json" && bt != "form" && bt != "raw" {
				return errors.New("类型必须是 json, form 或 raw")
			}
			data := strings.Join(args[1:], " ")
			state.Current.Body = data
			state.Current.ContentType = bt
			out := cmd.OutOrStdout()
			color.New(color.FgGreen).Fprintf(out, "✅ 设置请求体 (类型: %s)\n", bt)
			if len(data) > 200 {
				fmt.Fprintln(out, data[:200]+"...")
			} else {
				fmt.Fprintln(out, data)
			}
			return nil
		},
	}

	showBodyCmd := &cobra.Command{
		Use:   "showbody",
		Short: "显示当前模板的请求体",
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if state.Current.Body == "" {
				color.New(color.FgHiBlack).Fprintln(out, "当前没有设置请求体")
				return nil
			}
			fmt.Fprintf(out, "📝 请求体 (类型: %s):\n", state.Current.ContentType)
			fmt.Fprintln(out, state.Current.Body)
			return nil
		},
	}

	clearBodyCmd := &cobra.Command{
		Use:   "clearbody",
		Short: "清除当前模板的请求体",
		RunE: func(cmd *cobra.Command, args []string) error {
			state.Current.Body = ""
			state.Current.ContentType = "none"
			color.New(color.FgGreen).Fprintln(cmd.OutOrStdout(), "✅ 已清除请求体")
			return nil
		},
	}

	return []*cobra.Command{headerCmd, headersCmd, clearHeadersCmd, bodyCmd, showBodyCmd, clearBodyCmd}
}

// ---------- Collections ----------

func collectionCmds(state *State) []*cobra.Command {
	saveCmd := &cobra.Command{
		Use:   "save <name>",
		Short: "把当前请求模板保存到收藏",
		Args:  minArgs(1, "请提供收藏名称"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if state.Current.URL == "" {
				return errors.New("当前没有请求可保存（请先发送一个请求）")
			}
			state.Collections[args[0]] = state.Current
			state.saveCollections()
			color.New(color.FgGreen).Fprintf(cmd.OutOrStdout(), "✅ 已保存请求到收藏: %s\n", args[0])
			return nil
		},
	}

	loadCmd := &cobra.Command{
		Use:   "load <name>",
		Short: "从收藏加载请求到当前模板",
		Args:  minArgs(1, "请提供收藏名称"),
		RunE: func(cmd *cobra.Command, args []string) error {
			req, ok := state.Collections[args[0]]
			if !ok {
				return fmt.Errorf("收藏不存在: %s", args[0])
			}
			state.Current = req
			out := cmd.OutOrStdout()
			color.New(color.FgGreen).Fprintf(out, "✅ 已加载请求: %s\n", args[0])
			fmt.Fprintf(out, "  %s %s\n", req.Method, req.URL)
			return nil
		},
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "列出所有收藏",
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if len(state.Collections) == 0 {
				color.New(color.FgHiBlack).Fprintln(out, "没有收藏的请求")
				return nil
			}
			names := make([]string, 0, len(state.Collections))
			for n := range state.Collections {
				names = append(names, n)
			}
			sort.Strings(names)
			fmt.Fprintln(out, "⭐ 收藏的请求:")
			for _, n := range names {
				req := state.Collections[n]
				fmt.Fprintf(out, "  %s  %s %s\n",
					color.CyanString(n), color.GreenString(req.Method), req.URL)
			}
			return nil
		},
	}

	removeCmd := &cobra.Command{
		Use:   "remove <name>",
		Short: "删除收藏",
		Args:  minArgs(1, "请提供要删除的收藏名称"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, ok := state.Collections[args[0]]; !ok {
				return fmt.Errorf("收藏不存在: %s", args[0])
			}
			delete(state.Collections, args[0])
			state.saveCollections()
			color.New(color.FgGreen).Fprintf(cmd.OutOrStdout(), "✅ 已删除收藏: %s\n", args[0])
			return nil
		},
	}

	return []*cobra.Command{saveCmd, loadCmd, listCmd, removeCmd}
}

// ---------- History / replay / load test ----------

const maxRepeat = 10000

func historyCmds(state *State) []*cobra.Command {
	historyCmd := &cobra.Command{
		Use:   "history [clear|<n>]",
		Short: "查看 / 清除请求历史",
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if len(args) > 0 && args[0] == "clear" {
				state.History = []HistoryEntry{}
				state.saveHistory()
				color.New(color.FgGreen).Fprintln(out, "✅ 已清除历史")
				return nil
			}
			if len(state.History) == 0 {
				color.New(color.FgHiBlack).Fprintln(out, "没有请求历史")
				return nil
			}
			limit := len(state.History)
			if len(args) > 0 {
				if n, err := strconv.Atoi(args[0]); err == nil && n > 0 && n < limit {
					limit = n
				}
			}
			fmt.Fprintln(out, "📜 请求历史:")
			for i := 0; i < limit; i++ {
				e := state.History[i]
				ts := e.Timestamp
				if len(ts) > 19 {
					ts = ts[:19]
				}
				fmt.Fprintf(out, "  %d  %s  %s  %s  %s  %.1fms\n",
					i+1, ts, color.GreenString(e.Method), e.URL,
					statusColor(e.StatusCode).Sprintf("%d", e.StatusCode), e.ElapsedMs)
			}
			if len(state.History) > limit {
				fmt.Fprintf(out, "... 共 %d 条记录，显示最近 %d 条\n", len(state.History), limit)
			}
			return nil
		},
	}

	lastCmd := &cobra.Command{
		Use:   "last",
		Short: "重发上一次请求",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(state.History) == 0 {
				return errors.New("没有历史记录")
			}
			req := state.History[0].Request
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "⏳ 重发上一次请求: %s %s\n", req.Method, req.URL)
			return executeAndRender(cmd.Context(), out, state, req, true)
		},
	}

	repeatCmd := &cobra.Command{
		Use:   "repeat <n>",
		Short: "并发重复发送当前请求 n 次，输出 P50/P95/P99",
		Args:  minArgs(1, "请指定重复次数"),
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := strconv.Atoi(args[0])
			if err != nil || n <= 0 {
				return errors.New("请输入有效的正整数")
			}
			out := cmd.OutOrStdout()
			if n > maxRepeat {
				color.New(color.FgYellow).Fprintf(out, "⚠️  次数过多，限制为 %d\n", maxRepeat)
				n = maxRepeat
			}
			concurrency, _ := cmd.Flags().GetInt("concurrency")
			if concurrency <= 0 {
				return errors.New("并发数必须是正整数")
			}
			if concurrency > n {
				concurrency = n
			}
			req := state.Current
			if req.URL == "" {
				return errors.New("当前没有请求可重复（请先发送一个请求）")
			}
			return runRepeat(cmd.Context(), out, state, req, n, concurrency)
		},
	}
	repeatCmd.Flags().IntP("concurrency", "c", 1, "并发数")

	return []*cobra.Command{historyCmd, lastCmd, repeatCmd}
}

// runRepeat starts a worker pool and prints stats.
//
// Concurrency is coordinated via channels, no locks. Workers don't touch state directly
// they call the package-level httpClient (itself concurrency-safe) and send results back
// to the main goroutine for aggregation.
func runRepeat(ctx context.Context, out io.Writer, state *State, req Request, n, concurrency int) error {
	fmt.Fprintf(out, "⏳ 并发 %d 重复发送 %s 请求 %d 次 ...\n", concurrency, req.Method, n)

	type result struct {
		elapsed float64
		status  int
		err     error
	}
	jobs := make(chan struct{}, concurrency)
	results := make(chan result, n)

	var wg sync.WaitGroup
	for range concurrency {
		wg.Go(func() {
			for range jobs {
				res, err := doRequest(ctx, req, state.Env)
				if err != nil {
					var elapsed float64
					if res != nil {
						elapsed = res.ElapsedMs
					}
					results <- result{elapsed: elapsed, err: err}
					continue
				}
				// drain body so the connection can be reused
				io.Copy(io.Discard, io.LimitReader(res.Response.Body, maxResponseBytes))
				res.Response.Body.Close()
				results <- result{elapsed: res.ElapsedMs, status: res.Response.StatusCode}
			}
		})
	}
	go func() {
		for range n {
			jobs <- struct{}{}
		}
		close(jobs)
	}()
	go func() {
		wg.Wait()
		close(results)
	}()

	samples := make([]float64, 0, n)
	done, success := 0, 0
	for r := range results {
		done++
		if r.err != nil {
			fmt.Fprintf(out, "  [%d/%d] 失败: %v\n", done, n, r.err)
			continue
		}
		success++
		samples = append(samples, r.elapsed)
		fmt.Fprintf(out, "  [%d/%d] %s  %.2fms\n",
			done, n, statusColor(r.status).Sprintf("%d", r.status), r.elapsed)
	}
	if success == 0 {
		fmt.Fprintln(out, "\n❌ 所有请求均失败")
		return nil
	}
	s := computeStats(samples)
	fmt.Fprintf(out,
		"\n📊 结果: %d/%d 成功  min=%.2fms  mean=%.2fms  p50=%.2fms  p95=%.2fms  p99=%.2fms  max=%.2fms\n",
		success, n, s.Min, s.Mean, s.P50, s.P95, s.P99, s.Max)
	return nil
}

// ---------- System commands ----------

// exitFunc can be overridden by tests to avoid actually killing the test process with os.Exit.
var exitFunc = os.Exit

func miscCmds(state *State) []*cobra.Command {
	formatCmd := &cobra.Command{
		Use:       "format <pretty|raw|compact>",
		Short:     "设置 JSON 响应显示格式",
		Args:      minArgs(1, "请指定格式: pretty, raw, compact"),
		ValidArgs: []string{"pretty", "raw", "compact"},
		RunE: func(cmd *cobra.Command, args []string) error {
			mode := args[0]
			if mode != "pretty" && mode != "raw" && mode != "compact" {
				return errors.New("格式必须是 pretty, raw 或 compact")
			}
			state.FormatMode = mode
			state.saveConfig()
			color.New(color.FgGreen).Fprintf(cmd.OutOrStdout(), "✅ 响应格式已设置为: %s\n", mode)
			return nil
		},
	}

	clearCmd := &cobra.Command{
		Use:     "cls",
		Aliases: []string{"clear"},
		Short:   "清屏",
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprint(cmd.OutOrStdout(), "\033[H\033[2J")
			return nil
		},
	}

	exitCmd := &cobra.Command{
		Use:     "exit",
		Aliases: []string{"quit"},
		Short:   "退出程序",
		RunE: func(cmd *cobra.Command, args []string) error {
			color.New(color.FgGreen).Fprintln(cmd.OutOrStdout(), "👋 再见！")
			exitFunc(0)
			return nil
		},
	}

	return []*cobra.Command{formatCmd, clearCmd, exitCmd}
}

// minArgs is a cobra.Args implementation: returns our custom (Chinese) error when fewer than n args are given.
//
// Friendlier than cobra's default "requires at least N arg(s)".
func minArgs(n int, msg string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) < n {
			return errors.New(msg)
		}
		return nil
	}
}

// resetFlags restores every command's flags in the tree to their default values.
//
// The REPL must call this before each root.Execute, because cobra stores parsed flag
// values in pflag.Flag.Value and reusing the same tree across calls would "remember"
// the previous values.
func resetFlags(cmd *cobra.Command) {
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if !f.Changed {
			return
		}
		_ = f.Value.Set(f.DefValue)
		// For StringArray / StringSlice, DefValue is "[]" but they still need manual clearing;
		// pflag's Set already handles that, so here we just reset Changed.
		f.Changed = false
	})
	for _, c := range cmd.Commands() {
		resetFlags(c)
	}
}
