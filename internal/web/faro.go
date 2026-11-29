package web

import (
	"encoding/json"
	"net/http"
	"strings"
)

// faro serves /faro.js: the vendored Grafana Faro Web SDK (static/vendor, Apache-2.0) followed
// by a call that points it at the collector from Options.FaroURL. Every page loads this one
// script, so the collector URL lives in one place (the server's configuration) and not in the
// pages. With no FaroURL the script is empty and the pages send nothing.
//
// The collector URL is public by design (it is visible in any page load); no token or other
// secret belongs in it. The init call sets no user and strips query strings from page URLs, so
// a passcode or label can never be sent as a Faro attribute.
func (s *server) faro(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	if s.opts.FaroURL == "" {
		_, _ = w.Write([]byte("/* browser telemetry is off: the server has no --faro-url */\n"))
		return
	}
	sdk, err := static.ReadFile("static/vendor/faro-web-sdk.iife.js")
	if err != nil {
		http.Error(w, "faro sdk missing", http.StatusInternalServerError)
		return
	}
	url, _ := json.Marshal(s.opts.FaroURL)
	var b strings.Builder
	b.Write(sdk)
	b.WriteString("\n;(function () {\n  try {\n    var f = window.GrafanaFaroWebSdk;\n    if (!f || window.faro) return;\n    f.initializeFaro({\n      url: ")
	b.Write(url)
	b.WriteString(`,
      app: { name: "gambit.gra.fan", namespace: "observability-gambit", environment: "production" },
      instrumentations: f.getWebInstrumentations({ captureConsole: true }),
      sessionTracking: { persistent: false },
      beforeSend: function (item) {
        // No user is ever set; page URLs lose their query string (game ids and the like are not needed).
        if (item.meta) {
          delete item.meta.user;
          if (item.meta.page && item.meta.page.url) item.meta.page.url = String(item.meta.page.url).split("?")[0].split("#")[0];
        }
        return item;
      },
    });
  } catch (e) { /* telemetry must never break the page */ }
})();
`)
	_, _ = w.Write([]byte(b.String()))
}
