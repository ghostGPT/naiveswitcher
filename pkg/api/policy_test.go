package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"naiveswitcher/internal/config"
	"naiveswitcher/internal/types"
	"naiveswitcher/pkg/common"
	"naiveswitcher/pkg/redact"
)

func TestAutoSwitchNodePolicy(t *testing.T) {
	previous := common.BasePath
	common.BasePath = t.TempDir()
	t.Cleanup(func() { common.BasePath = previous })
	const v4 = "https://u:secret@192.0.2.1?peer=hk.private.test"
	const v6 = "https://u:secret@[2001:db8::1]?peer=hk.private.test"
	const another = "https://u:secret@192.0.2.2?peer=hk.private.test"
	id4, id6 := redact.ServerID(v4), redact.ServerID(v6)
	state := &types.GlobalState{}
	state.SetServers([]string{v4, v6})
	state.SetCurrentServer(v6)
	mux := webHandler(state, &config.Config{}, nil, nil)
	const path = "/api/auto-switch/nodes"
	check := func(r *http.Request, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got %d, want %d: %s", w.Code, want, w.Body)
		}
		return w.Body.String()
	}
	post := func(body string, code int) { t.Helper(); check(jsonRequest(path, body), code) }
	for _, body := range []string{"{}", `{"enabled":false}`, `{"id":"abc"}`, `{"id":"abc","enabled":null}`, `{"id":"abc","enabled":false,"default_enabled":true}`} {
		post(body, 400)
	}
	check(httptest.NewRequest("POST", path, nil), 415)
	check(httptest.NewRequest("GET", path, nil), 405)
	post(`{"id":"unknown","enabled":false}`, 409)
	post(`{"id":"`+id6+`","enabled":false}`, 200)
	post(`{"id":"`+id4+`","enabled":false}`, 409)
	before := state.Settings()
	if before.NodePolicy.Enabled(id6) || !before.NodePolicy.Enabled(id4) || !before.NodePolicy.Enabled("new") || state.CurrentServer() != v6 || !state.HasServer(v6) {
		t.Fatal("wrong blacklist or excluded entry no longer usable manually")
	}
	check(jsonRequest("/api/auto-switch", `{"action":"pause"}`), 200)
	post(`{"default_enabled":false}`, 200)
	state.SetServers([]string{another, v6, v4})
	body := check(httptest.NewRequest("GET", "/api/status", nil), 200)
	if strings.Count(body, `"auto_switch":true`) != 1 || strings.Count(body, `"auto_switch":false`) != 2 || !strings.Contains(body, `"auto_switch_default":false`) || strings.Contains(body, "private") || strings.Contains(body, "secret") {
		t.Fatal(body)
	}
	saved, err := types.LoadPersistedState(common.BasePath)
	if err != nil || !saved.AutoSwitchPaused || saved.LockedServer != v6 || !saved.NodePolicy.Enabled(id4) || saved.NodePolicy.Enabled(id6) || saved.NodePolicy.Enabled("new") {
		t.Fatal("did not persist per-address whitelist with existing lock")
	}
	check(jsonRequest("/api/auto-switch", `{"action":"resume"}`), 200)
	saved, err = types.LoadPersistedState(common.BasePath)
	if err != nil || saved.AutoSwitchPaused || saved.LockedServer != "" || !saved.NodePolicy.Enabled(id4) || saved.NodePolicy.Enabled(id6) {
		t.Fatal("resuming reset preferences")
	}
	post(`{"id":"`+id6+`","enabled":true}`, 200)
	if !state.Settings().NodePolicy.Enabled(id6) || before.NodePolicy.Enabled(id6) {
		t.Fatal("could not re-enable entry or mutated previous snapshot")
	}
	common.BasePath += "/missing"
	post(`{"id":"`+id6+`","enabled":false}`, 500)
	if !state.Settings().NodePolicy.Enabled(id6) {
		t.Fatal("failed save applied to running process")
	}
}
