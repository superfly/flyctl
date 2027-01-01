package deploystack

import (
	"slices"
	"strings"
	"testing"
)

// Ensure only enabled programs in the selected configuration and its
// named includes contribute, and that one exec cannot erase its peers.
func TestSupervisorProcesses(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM alpine
COPY supervisor.ini /etc/supervisord.conf
COPY api.conf worker.conf /etc/jobs/
COPY worker.sh /service/
CMD ["supervisord","-c","/etc/supervisord.conf"]`), Context: fixture(map[string]string{
		"supervisor.ini": "[include]\nfiles = jobs/*.conf\n[program:off]\ncommand=node leak.js\nautostart=false\n[program:unknown]\ncommand=%(ENV_COMMAND)s",
		"api.conf":       "[program:web]\ncommand=/opt/bin/gunicorn 'app:create()' ; application\nautostart=true # enabled\n",
		"worker.conf":    "[program:worker]\ndirectory=/service\ncommand=./worker.sh\n",
		"worker.sh":      "#!/bin/sh\nexec ruby run.rb",
		"unused.conf":    "[program:x]\ncommand=node app.ts",
	})}
	s := analyze(t, in)
	if s.Language != "mixed" {
		t.Fatalf("independent services: %+v", s)
	}
	checkTools(t, s, tool{"gunicorn", "startup", "start", false}, tool{"ruby", "startup", "start", false})
	in.Excludes = []string{"worker.conf"}
	s = analyze(t, in)
	if s.Language != "python" || slices.ContainsFunc(s.Tools, func(v tool) bool { return v.ID == "node" || v.ID == "ruby" }) {
		t.Fatalf("inactive service: %+v", s)
	}
}

// Ensure scanning an s6 directory follows active run files with the
// service's working directory and skips down markers and unrelated trees.
func TestS6Processes(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM alpine
COPY services /etc/services
CMD ["s6-svscan","/etc/services"]`), Context: fixture(map[string]string{
		"services/web/run":     "#!/bin/sh\nexec su-exec app node server.ts",
		"services/nginx/run":   "#!/bin/sh\nexec nginx -g 'daemon off;'",
		"services/worker/run":  "#!/bin/sh\nexec ruby run.rb",
		"services/worker/down": "",
		"other/api/run":        "#!/bin/sh\nexec python3 app.py",
	})}
	s := analyze(t, in)
	if s.Language != "typescript" {
		t.Fatalf("service: %+v", s)
	}
	checkTools(t, s, tool{"nginx", "startup", "start", false}, tool{"node", "startup", "start", false})
	in.Processes = [][]string{{"s6-svscan", "/unrelated"}}
	if s = analyze(t, in); s.Language != "unknown" {
		t.Fatalf("wrong scan directory: %+v", s)
	}
}

// Ensure redundant helper invocations yield to a distinct build tool,
// without sacrificing launch evidence or merging install and use.
func TestBusyBuildRetention(t *testing.T) {
	in := Input{Dockerfile: []byte("FROM alpine AS b\nRUN apt update && apt update && apk add git curl wget openssl chromium ffmpeg imagemagick redis sqlite nginx tini && yarn build\nFROM node\nCOPY --from=b /dist /app\nCMD node /app/server.js")}
	s := analyze(t, in)
	if !slices.Contains(s.Reasons, "truncated") || len(s.Tools) > 16 || strings.Contains(Analyze(in), "server.js") {
		t.Fatalf("limits: %+v", s)
	}
	checkTools(t, s, tool{"yarn", "build", "invoke", true}, tool{"node", "startup", "start", false}, tool{"apt", "build", "invoke", false})
}
