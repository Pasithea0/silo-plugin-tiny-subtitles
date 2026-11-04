package server

import (
	"fmt"
	"html"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/app"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/config"
	"github.com/Pasithea0/silo-plugin-tiny-subtitles/internal/engine"
)

// handleStatus renders the operator's page: what is running, what the Silo AI
// provider should point at, and what the last requests did.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	report := s.app().Report(r.Context())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(renderStatus(report)))
}

func renderStatus(report app.Report) string {
	settings := report.Settings
	var builder strings.Builder
	builder.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8">`)
	builder.WriteString(`<meta name="viewport" content="width=device-width,initial-scale=1">`)
	builder.WriteString(`<title>Tiny Subtitles</title><style>
:root { color-scheme: light dark; }
body { font: 14px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; color: var(--foreground); margin: 0; padding: 18px; }
h1 { font-size: 18px; margin: 0 0 4px; }
h2 { font-size: 14px; margin: 22px 0 8px; text-transform: uppercase; letter-spacing: .06em; color: var(--muted-foreground); }
p.lede { margin: 0 0 4px; color: var(--muted-foreground); }
table { border-collapse: collapse; width: 100%; }
th, td { text-align: left; padding: 6px 10px 6px 0; border-bottom: 1px solid var(--border); vertical-align: top; }
th { color: var(--muted-foreground); font-weight: 600; white-space: nowrap; }
code, pre { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 13px; }
pre { background: var(--card); border: 1px solid var(--border); border-radius: 8px; padding: 10px; overflow-x: auto; white-space: pre-wrap; }
.ok { color: #16a34a; font-weight: 600; }
.bad { color: #dc2626; font-weight: 600; }
.warn { color: #d97706; font-weight: 600; }
</style></head><body>`)

	fmt.Fprintf(&builder, `<h1>Tiny Subtitles</h1><p class="lede">Version %s · Silo plugin <code>pasithea.tiny-subtitles</code> · up %s</p>`,
		html.EscapeString(report.Version), humanDuration(time.Since(report.StartedAt)))

	if report.Problem != "" {
		fmt.Fprintf(&builder, `<h2>Needs attention</h2><p class="bad">%s</p>`, html.EscapeString(report.Problem))
	} else {
		builder.WriteString(`<h2>Needs attention</h2><p class="ok">Nothing — the endpoint is ready.</p>`)
	}

	// The one thing an operator copies into Silo.
	baseURL := fmt.Sprintf("http://%s:%d/v1", settings.ListenHost, settings.ListenPort)
	fmt.Fprintf(&builder, `<h2>Use it from Silo</h2><p>Admin Settings → AI Services → add a provider with base URL <code>%s</code>, declare the speech-to-text capability, and choose model <code>%s</code>. Then enable “Create subtitles from audio”.</p>`,
		html.EscapeString(baseURL), html.EscapeString(settings.ModelName))

	builder.WriteString(`<h2>Engine</h2><table>`)
	row(&builder, "Recognizer", engineDescription(settings))
	row(&builder, "Word-timestamp refinement", refineDescription(settings, report))
	row(&builder, "Model directory", settings.ModelDir)
	if settings.NeedsWorker() {
		row(&builder, "Node", versionOrProblem(report.NodeVersion, report.NodeError))
		row(&builder, "Worker", workerDescription(report))
		row(&builder, "Worker packages", packageDescription(report))
	}
	if report.EndpointInUse {
		row(&builder, "Transcription endpoint", settings.ASREndpoint)
	}
	row(&builder, "Requests so far", fmt.Sprintf("%d (%s of audio)", report.Requests, humanDuration(time.Duration(report.AudioSeconds*float64(time.Second)))))
	builder.WriteString(`</table>`)

	if report.Warm != nil {
		builder.WriteString(`<h2>Models</h2><table><tr><th>Engine</th><th>Loaded</th><th>Downloaded</th><th>SDK</th></tr>`)
		names := make([]string, 0, len(report.Warm))
		for name := range report.Warm {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			info := report.Warm[name]
			state := `<span class="ok">yes</span>`
			if !info.OK {
				state = fmt.Sprintf(`<span class="bad">%s</span>`, html.EscapeString(info.Error))
			}
			fmt.Fprintf(&builder, `<tr><td>%s</td><td>%s</td><td>%.0fs</td><td>%s</td></tr>`,
				html.EscapeString(name), state, info.LoadedInSeconds, html.EscapeString(info.SDKVersion))
		}
		builder.WriteString(`</table>`)
	}

	if len(report.Records) > 0 {
		builder.WriteString(`<h2>Recent chunks</h2><table><tr><th>When</th><th>Audio</th><th>Words</th><th>Cues</th><th>Engine</th><th>Total</th></tr>`)
		for _, record := range report.Records {
			state := fmt.Sprintf("%d ms", record.TotalMillis)
			if record.Error != "" {
				state = fmt.Sprintf(`<span class="bad">%s</span>`, html.EscapeString(record.Error))
			}
			fmt.Fprintf(&builder, `<tr><td>%s</td><td>%.1fs</td><td>%d</td><td>%d</td><td>%s</td><td>%s</td></tr>`,
				record.At.Format("15:04:05"), record.AudioSeconds, record.Words, record.Cues,
				html.EscapeString(record.Engine), state)
		}
		builder.WriteString(`</table>`)
	}

	if note := strings.TrimSpace(report.InstallNote); note != "" {
		fmt.Fprintf(&builder, `<h2>Installer output</h2><pre>%s</pre>`, html.EscapeString(tail(note, 4000)))
	}
	builder.WriteString(`</body></html>`)
	return builder.String()
}

func row(builder *strings.Builder, label, value string) {
	fmt.Fprintf(builder, `<tr><th>%s</th><td>%s</td></tr>`, html.EscapeString(label), value)
}

func engineDescription(settings config.Settings) string {
	if settings.Engine == config.EngineEndpoint {
		return fmt.Sprintf(`<code>endpoint</code> — an OpenAI-compatible server you run, model <code>%s</code>`, html.EscapeString(settings.ASREndpointModel))
	}
	return `<code>voz</code> — Desert Ant Voz, on this machine`
}

func refineDescription(settings config.Settings, report app.Report) string {
	if !settings.Refine {
		return "off"
	}
	return "on — Desert Ant Align corrects word starts and ends (" + strings.Join(report.AlignLanguages, ", ") + ")"
}

func versionOrProblem(version, problem string) string {
	if problem != "" {
		return fmt.Sprintf(`<span class="bad">%s</span>`, html.EscapeString(problem))
	}
	return html.EscapeString(version)
}

func workerDescription(report app.Report) string {
	if report.WorkerError != "" {
		return fmt.Sprintf(`<span class="bad">%s</span>`, html.EscapeString(report.WorkerError))
	}
	if report.Worker == nil {
		return `<span class="warn">not started</span>`
	}
	engines := make([]string, 0, len(report.Worker.Engines))
	for name, status := range report.Worker.Engines {
		state := "idle"
		if status.Loaded {
			state = "loaded"
		}
		if status.Error != "" {
			state = status.Error
		}
		engines = append(engines, fmt.Sprintf("%s (%s)", name, state))
	}
	sort.Strings(engines)
	return fmt.Sprintf(`<span class="ok">%d/%d running</span> on %s · %s`,
		report.WorkerAlive, report.WorkerSize, html.EscapeString(report.Worker.Node), html.EscapeString(strings.Join(engines, ", ")))
}

func packageDescription(report app.Report) string {
	if report.InstallError != "" {
		return fmt.Sprintf(`<span class="bad">%s</span>`, html.EscapeString(report.InstallError))
	}
	if !report.DepsInstalled {
		if report.Installing {
			return `<span class="warn">installing now</span>`
		}
		return fmt.Sprintf(`<span class="warn">not installed</span> — run the “Warm models” task in Silo's Tasks page (needs node %d+)`, engine.MinNodeMajor)
	}
	names := make([]string, 0, len(report.Dependencies))
	for name, version := range report.Dependencies {
		names = append(names, name+"@"+version)
	}
	sort.Strings(names)
	return fmt.Sprintf(`<span class="ok">installed</span> %s · %s`,
		html.EscapeString(strings.Join(names, ", ")), report.DependenciesAt.Format("2006-01-02 15:04"))
}

func humanDuration(duration time.Duration) string {
	if duration < time.Minute {
		return fmt.Sprintf("%ds", int(duration.Seconds()))
	}
	if duration < time.Hour {
		return fmt.Sprintf("%dm", int(duration.Minutes()))
	}
	hours := int(duration.Hours())
	minutes := int(duration.Minutes()) - hours*60
	return fmt.Sprintf("%dh%02dm", hours, minutes)
}

func tail(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return "…" + text[len(text)-limit:]
}
