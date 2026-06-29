package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/fatih/color"
)

const (
	maxHeadersDisplayed     = 15
	defaultBodyDisplayBytes = 1500
)

// statusColor returns the color for an HTTP status code:
// <300 green, <400 yellow, >=400 red.
func statusColor(code int) *color.Color {
	switch {
	case code >= 400:
		return color.New(color.FgRed)
	case code >= 300:
		return color.New(color.FgYellow)
	default:
		return color.New(color.FgGreen)
	}
}

// renderResponse prints the status line, a header summary, and the body.
//
// JSON bodies are formatted per formatMode (pretty | raw | compact);
// text bodies longer than defaultBodyDisplayBytes are truncated;
// images only print their size.
func renderResponse(w io.Writer, resp *http.Response, body []byte, elapsedMs float64, formatMode string) {
	statusColor(resp.StatusCode).Fprintf(w, "HTTP %d %s\n", resp.StatusCode, http.StatusText(resp.StatusCode))
	fmt.Fprintf(w, "⏱️  %.2fms  📦 %d bytes\n", elapsedMs, resp.ContentLength)

	fmt.Fprintln(w, "\n📋 响应头:")
	n := 0
	for k, v := range resp.Header {
		if n >= maxHeadersDisplayed {
			fmt.Fprintf(w, "... 还有 %d 个头部\n", len(resp.Header)-maxHeadersDisplayed)
			break
		}
		if len(v) > 0 {
			fmt.Fprintf(w, "  %s: %s\n", color.YellowString(k), v[0])
		}
		n++
	}

	fmt.Fprintln(w, "\n📄 响应体:")
	ct := resp.Header.Get("Content-Type")
	switch {
	case strings.Contains(ct, "application/json"):
		renderJSON(w, body, formatMode)
	case strings.Contains(ct, "image/"):
		fmt.Fprintf(w, "🖼️  二进制数据 (%d bytes)\n", len(body))
	default:
		renderText(w, body)
	}
	fmt.Fprintln(w)
}

func renderJSON(w io.Writer, body []byte, mode string) {
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		renderText(w, body)
		return
	}
	switch mode {
	case "compact":
		out, _ := json.Marshal(data)
		fmt.Fprintln(w, string(out))
	case "raw":
		fmt.Fprintln(w, string(body))
	default: // pretty
		out, _ := json.MarshalIndent(data, "", "  ")
		fmt.Fprintln(w, string(out))
	}
}

func renderText(w io.Writer, body []byte) {
	if len(body) > defaultBodyDisplayBytes {
		fmt.Fprintln(w, string(body[:defaultBodyDisplayBytes])+"...")
		return
	}
	fmt.Fprintln(w, string(body))
}
