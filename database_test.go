package main

import (
	"context"
	"encoding/json"
	"go.uber.org/mock/gomock"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testVault(t interface {
	Helper()
	Fatal(...any)
	Cleanup(func())
	Skip(...any)
}, c command) *vault {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("provide an isolated test PostgreSQL database")
	}
	prefix := "test_" + newID()[:12] + "_"
	db, e := openStore(dsn, strings.Repeat("A", 43)+"=", prefix)
	if e != nil {
		t.Fatal(e)
	}
	pool, _ := db.DB.DB()
	t.Cleanup(func() { db.Migrator().DropTable(&Intent{}, &Account{}); pool.Close() })
	return &vault{db, c, [2]string{"a.json", "b.json"}}
}

func TestPersistence(t *testing.T) {
	path, _ := filepath.Abs("fake.sh")
	control := t.TempDir()
	start := filepath.Join(control, "hold")
	if os.WriteFile(start, nil, 0600) != nil {
		t.Fatal("cannot create gate")
	}
	defer os.Remove(start)
	c := command{path, t.TempDir(), []string{control}}
	v := testVault(t, c)
	ctx := context.Background()
	l := loginSession{cli: v, store: v, gate: make(chan struct{}, 1)}
	check := func(action string) result {
		out, e := l.check(ctx, loginInput{action, true})
		if e != nil {
			t.Fatal(e)
		}
		return out
	}
	link := check("")["authorization_url"]
	if check("")["authorization_url"] != link {
		t.Fatal("rotated link")
	}
	if _, e := v.Run(ctx, "hotword"); e != nil {
		t.Fatal(e)
	}
	if os.Remove(start) != nil {
		t.Fatal("cannot release gate")
	}
	<-l.done
	if check("")["status"] != "authenticated" {
		t.Fatal("login did not finish")
	}
	a, err := v.account(ctx)
	if err != nil || strings.Contains(string(a.Sealed), "synthetic") {
		t.Fatal("unprotected credentials")
	}
	reopened, e := openStore(os.Getenv("TEST_DATABASE_URL"), strings.Repeat("A", 43)+"=", v.NamingStrategy.TableName(""))
	if e != nil {
		t.Fatal(e)
	}
	pool, _ := reopened.DB.DB()
	defer pool.Close()
	restart := &vault{reopened, c, v.files}
	if _, e = restart.Run(ctx, "get-token"); e != nil {
		t.Fatal("restart recovery failed")
	}
	b := service{runner: v, db: v.database}
	lat, lng := 0., 0.
	i := input{Keyword: "sample", City: 1, Lat: &lat, Lng: &lng}
	out, e := b.search(ctx, i)
	if e != nil {
		t.Fatal(e)
	}
	id := out["products"].([]product)[0].Selection
	base, suffix, bound := strings.Cut(id, ".")
	var saved Intent
	if !bound || v.Where(&Intent{ID: base}).First(&saved).Error != nil {
		t.Fatal("missing opaque selection")
	}
	raw, err := v.box.Open(nil, nil, saved.Item, []byte(base))
	var stored display
	if err != nil || json.Unmarshal(raw, &stored) != nil || stored.Lat != "" || stored.Lng != "" {
		t.Fatal("stored the search fix")
	}
	if _, err := b.prepare(ctx, purchase{base, 2}); err != invalid {
		t.Fatal("stripped center accepted")
	}
	if _, err := b.prepare(ctx, purchase{base + ".broken", 2}); err != invalid {
		t.Fatal("malformed center accepted")
	}
	if b.openCenter(newID(), suffix, &stored) != invalid {
		t.Fatal("center transplanted between offers")
	}
	// Existing active sessions can still prepare offers from before the upgrade.
	legacy := Intent{ID: newID(), Generation: a.Generation, Request: newID(), Product: "legacy", Store: "demo", City: 1, State: "selected"}
	data, _ := json.Marshal(display{Product: "Sample", Store: "Demo", Lat: "0", Lng: "0"})
	legacy.Item = v.box.Seal(nil, nil, data, []byte(legacy.ID))
	if v.Create(&legacy).Error != nil {
		t.Fatal(storage)
	}
	if _, err := b.prepare(ctx, purchase{legacy.ID, 1}); err != nil {
		t.Fatal("legacy selection rejected")
	}
	selection := purchase{id, 2}
	preview, e := b.prepare(ctx, selection)
	if e != nil {
		t.Fatal(e)
	}
	if _, exists := preview["expires"]; exists {
		t.Fatal("unexpected preview deadline")
	}
	replay, e := b.prepare(ctx, selection)
	if e != nil || replay["preview_id"] != preview["preview_id"] {
		t.Fatal("duplicate preview")
	}
	if _, e = b.prepare(ctx, purchase{id, 1}); e != consumed {
		t.Fatal("quantity changed")
	}
	input := confirmation{ID: preview["preview_id"].(string)}
	prefix, _, _ := strings.Cut(input.ID, ".")
	for _, bad := range []string{prefix, prefix + ".broken"} {
		if _, err := b.confirm(ctx, confirmation{ID: bad}); err != invalid {
			t.Fatal("corrupt center consumed a preview")
		}
	}
	if _, e = b.confirm(ctx, confirmation{ID: input.ID, Confirmed: new(false)}); e != invalid {
		t.Fatal("ignored explicit refusal")
	}
	other := service{runner: restart, db: reopened}
	responses := make(chan error, 2)
	for _, svc := range []*service{&b, &other} {
		go func() { _, err := svc.confirm(ctx, input); responses <- err }()
	}
	e1, e2 := <-responses, <-responses
	if !(e1 == nil && e2 == consumed || e2 == nil && e1 == consumed) {
		t.Fatalf("unexpected results: %v %v", e1, e2)
	}
	if _, e = other.confirm(ctx, input); e != consumed {
		t.Fatal("replay")
	}
	if check("logout")["status"] != "signed_out" {
		t.Fatal("logout")
	}
	if _, e = restart.Run(ctx, "get-token"); e != loginRequired {
		t.Fatal("old session restored")
	}
	if e = v.replace(ctx, a.Generation, a); e != storage {
		t.Fatal("stale update")
	}
	if _, e = b.prepare(ctx, selection); e != loginRequired {
		t.Fatal("stale preview")
	}
	if _, e = l.check(ctx, loginInput{Action: "logout"}); e != invalid {
		t.Fatal("logout without consent")
	}
	if _, e = l.check(ctx, loginInput{Action: "unknown"}); e != invalid {
		t.Fatal("unknown action")
	}
	check("reauthorize")
	<-l.done
	if _, err := v.Run(ctx, "search", "--keyword", "expired"); err != loginRequired {
		t.Fatal("session not invalidated")
	}
	if _, err := v.Run(ctx, "get-token"); err != loginRequired {
		t.Fatal("stale session")
	}
}

func TestVaultFailures(t *testing.T) {
	v := testVault(t, command{"/missing", t.TempDir(), nil})
	ctx := context.Background()
	a, _ := v.account(ctx)
	c, err := v.home(a)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(c.state)
	for _, body := range []string{"", "{}", "null", "[]", `{"device_token":""}`, `{"device_token":"demo"}`} {
		os.WriteFile(filepath.Join(c.state, "a.json"), []byte(body), 0600)
		if _, err = v.capture(ctx, c, a.Generation); err != credentials {
			t.Fatal("incomplete pair accepted")
		}
	}
	os.WriteFile(filepath.Join(c.state, "b.json"), []byte(`{"session":"demo"}`), 0600)
	a.Sealed, err = v.capture(ctx, c, a.Generation)
	if err != nil {
		t.Fatal(err)
	}
	a.Sealed[0] ^= 1
	if _, err = v.home(a); err != credentials {
		t.Fatal("accepted corrupted session")
	}
	l := loginSession{store: v, cli: v, gate: make(chan struct{}, 1)}
	if out, e := l.check(ctx, loginInput{}); e != nil || out["status"] != "failed" {
		t.Fatal("failure expected")
	}
	pending := Account{Phase: "awaiting", Generation: newID(), Deadline: time.Now().Add(-time.Second)}
	old, _ := v.account(ctx)
	if v.replace(ctx, old.Generation, pending) != nil {
		t.Fatal(storage)
	}
	if out, e := l.check(ctx, loginInput{}); e != nil || out["status"] != "expired" {
		t.Fatal("expected expiry")
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = v.account(cancelCtx); err != storage {
		t.Fatal("database failure")
	}
	if _, err = l.check(cancelCtx, loginInput{}); err == nil {
		t.Fatal("canceled check")
	}
}

func TestLoginTransitions(t *testing.T) {
	path, _ := filepath.Abs("fake.sh")
	dir := t.TempDir()
	v := testVault(t, command{path, t.TempDir(), []string{dir}})
	ctx := context.Background()
	l := loginSession{cli: v, store: v, gate: make(chan struct{}, 1)}
	set := func(name, body string) {
		file := filepath.Join(dir, name)
		if body == "" {
			if e := os.Remove(file); e != nil {
				t.Fatal(e)
			}
			return
		}
		if e := os.WriteFile(file, []byte(body), 0600); e != nil {
			t.Fatal(e)
		}
	}
	check := func(action, want string) {
		out, err := l.check(ctx, loginInput{action, true})
		if err != nil || out["status"] != want {
			t.Fatalf("unexpected status for %s: %v", action, err)
		}
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	l.gate <- struct{}{}
	if _, e := l.check(cancelCtx, loginInput{}); e == nil {
		t.Fatal("ignored cancellation")
	}
	<-l.gate
	check("", "awaiting")
	check("logout", "signed_out")
	if a, _ := v.account(ctx); len(a.Sealed) != 0 {
		t.Fatal("resurrected session")
	}
	set("auth-get-code", `{"ok":true,"type":"auth_link","url":"http://example.invalid"}`)
	check("", "failed")
	check("check", "failed")
	for _, body := range []string{`{"ok":true,"type":"auth_link"}`, `{"ok":true,"type":"unexpected"}`} {
		set("auth-get-code", body)
		check("retry", "failed")
	}
	set("auth-get-code", "")
	check("", "awaiting")
	<-l.done
	check("check", "authenticated")
	check("logout", "signed_out")
	set("auth-get-code", `{"ok":true,"type":"auth_link"}`)
	check("", "failed")
	set("auth-get-code", "")
	for _, name := range []string{"auth-poll-token", "get-token", "check-login"} {
		set(name, `{"ok":false,"error":"UNKNOWN"}`)
		check("retry", "awaiting")
		<-l.done
		check("check", "failed")
		set(name, "")
	}
	set("auth-poll-token", `{"ok":true}`)
	check("retry", "awaiting")
	<-l.done
	check("", "expired")
	set("auth-poll-token", "")
	check("retry", "awaiting")
	<-l.done
	check("", "authenticated")
	for _, cmd := range []string{"get-token", "check-login"} {
		before, _ := v.account(ctx)
		set(cmd, `{"ok":false,"error":"NETWORK"}`)
		if _, e := l.check(ctx, loginInput{}); e != failed {
			t.Fatal("network failure reported as signed in")
		}
		current, err := v.account(ctx)
		if err != nil || current.Generation != before.Generation || current.Phase != "authenticated" || len(current.Sealed) == 0 {
			t.Fatal("transient error revoked credentials")
		}
		set(cmd, `{"ok":false,"error":"NO_TOKEN"}`)
		check("", "expired")
		expired, err := v.account(ctx)
		if err != nil || expired.Generation == before.Generation || expired.Phase != "expired" || len(expired.Sealed) != 0 {
			t.Fatal("expired credentials retained")
		}
		set(cmd, "")
		check("retry", "awaiting")
		<-l.done
	}
	set("logout", `{"ok":true,"cli_cache_cleared":true}`)
	if _, e := l.check(ctx, loginInput{"logout", true}); e == nil {
		t.Fatal("unverified logout")
	}
	if a, _ := v.account(ctx); a.Phase != "signed_out" || len(a.Sealed) != 0 {
		t.Fatal("revocation failed")
	}
	set("logout", "")
	check("", "awaiting")
	<-l.done
	set("logout", `{"ok":true,"cli_cache_cleared":false}`)
	if _, e := l.check(ctx, loginInput{"logout", true}); e == nil {
		t.Fatal("unverified cache removal")
	}
	set("logout", "")
	check("", "awaiting")
	<-l.done
	check("reauthorize", "awaiting")
	<-l.done
	check("", "authenticated")
	if _, e := v.Run(context.WithValue(ctx, accountKey{}, "stale"), "get-token"); e != loginRequired {
		t.Fatal("cross-account execution")
	}
}

func TestOrderFailures(t *testing.T) {
	path, _ := filepath.Abs("fake.sh")
	dir := t.TempDir()
	v := testVault(t, command{path, t.TempDir(), []string{dir}})
	ctx := context.Background()
	l := loginSession{cli: v, store: v, gate: make(chan struct{}, 1)}
	if _, e := l.check(ctx, loginInput{}); e != nil {
		t.Fatal(e)
	}
	<-l.done
	b := service{runner: v, db: v.database}
	a, _ := v.account(ctx)
	if _, err := b.prepare(ctx, purchase{"missing", 1}); err != consumed {
		t.Fatal("foreign selection")
	}
	i := input{City: 1, Lat: new(float64), Lng: new(float64)}
	// Upstream identifiers are opaque. Display strings are not command flags.
	listing := reply{RequestID: newID(), ProductList: []product{{
		ProductID: "offer-1", PoiID: "store.2", ProductName: "-Demo", PoiName: "Sample",
	}}}
	if err := b.bind(ctx, a, i, listing); err != nil {
		t.Fatal(err)
	}
	large, err := b.prepare(ctx, purchase{listing.ProductList[0].Selection, 100})
	if err != nil || large["quantity"] != 100 || large["product_name"] != "-Demo" {
		t.Fatal("offer or quantity discarded before preview")
	}
	item := product{ProductID: "A", PoiID: "B", ProductName: "Sample", PoiName: "Demo"}
	for _, test := range []struct {
		cmd, body string
		want      error
	}{
		{"check-wx-ai-pay", `{"ok":true}`, unsupported},
		{"get-device-token", `{"ok":true}`, unsupported},
		{"order", `{"ok":false,"error":"TIMEOUT"}`, uncertain},
		{"order", `{"ok":true,"success":true,"orderId":"Z","useWxAIPay":true}`, uncertain},
	} {
		v1 := reply{RequestID: newID(), ProductList: []product{item, {}}}
		if err := b.bind(ctx, a, i, v1); err != nil {
			t.Fatal(err)
		}
		selection := purchase{v1.ProductList[0].Selection, 2}
		out, err := b.prepare(ctx, selection)
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := out["reference_price_cny"]; exists {
			t.Fatal("made up price")
		}
		id := out["preview_id"].(string)
		file := filepath.Join(dir, test.cmd)
		os.WriteFile(file, []byte(test.body), 0600)
		if _, e := b.confirm(ctx, confirmation{ID: id}); e != test.want {
			t.Fatalf("unexpected outcome %v", e)
		}
		if _, e := b.confirm(ctx, confirmation{ID: id}); e != consumed {
			t.Fatal("duplicate")
		}
		if _, e := b.prepare(ctx, selection); e != consumed {
			t.Fatal("reopened order")
		}
		os.Remove(file)
	}
	for cmd, body := range map[string]string{
		"check-wx-ai-pay": `{"ok":true,"useWxAIPay":true}`,
		"order":           `{"ok":true,"success":true,"orderId":"Z","useWxAIPay":true,"WeixinPay-Required":"synthetic-challenge"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, cmd), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	listing = reply{RequestID: newID(), ProductList: []product{item}}
	if err := b.bind(ctx, a, i, listing); err != nil {
		t.Fatal(err)
	}
	preview, err := b.prepare(ctx, purchase{listing.ProductList[0].Selection, 1})
	if err != nil {
		t.Fatal(err)
	}
	output, err := b.confirm(ctx, confirmation{ID: preview["preview_id"].(string)})
	if err != nil || output["WeixinPay-Required"] != "synthetic-challenge" || output["status"] != "unpaid" {
		t.Fatal("missing host handoff", err)
	}
	card, structured, err := cardResult("confirm_order", output)
	visible, _ := json.Marshal(card.Content)
	if err != nil || strings.Contains(string(visible), "synthetic-challenge") || structured.(result)["WeixinPay-Required"] != "synthetic-challenge" {
		t.Fatal("invalid handoff visibility")
	}
	if err := os.WriteFile(filepath.Join(dir, "order"), []byte(`{"ok":true,"success":true,"orderId":"NoRoute","useWxAIPay":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	listing = reply{RequestID: newID(), ProductList: []product{item}}
	if err := b.bind(ctx, a, i, listing); err != nil {
		t.Fatal(err)
	}
	preview, err = b.prepare(ctx, purchase{listing.ProductList[0].Selection, 1})
	if err != nil {
		t.Fatal(err)
	}
	confirm := confirmation{ID: preview["preview_id"].(string)}
	output, err = b.confirm(ctx, confirm)
	if err != nil || output["status"] != "payment_unavailable" || output["order_id"] != "NoRoute" {
		t.Fatal("missing checkout warning", err)
	}
	if _, err := b.confirm(ctx, confirm); err != consumed {
		t.Fatal("order without payment route was replayed")
	}
	bad := Intent{ID: newID(), Generation: a.Generation, Item: []byte("broken"), Preview: newID(), State: "pending"}
	if v.Create(&bad).Error != nil {
		t.Fatal(storage)
	}
	if _, err := b.prepare(ctx, purchase{bad.ID, 1}); err != failed {
		t.Fatal("corrupt preview")
	}
	if _, err := b.confirm(ctx, confirmation{ID: bad.Preview}); err != uncertain {
		t.Fatal("corrupt binding")
	}
	if _, err := b.confirm(ctx, confirmation{ID: "invalid"}); err != consumed {
		t.Fatal("unknown selection")
	}
	if httpsLink("http://example.invalid") || httpsLink("https://demo@example.invalid") {
		t.Fatal("unsafe URL")
	}
}

func TestConfig(t *testing.T) {
	for _, files := range []string{"", "same,same", "../outside,x", ".,x", "x,y"} {
		t.Setenv("CLI_STATE_FILES", files)
		t.Setenv("DATABASE_URL", "")
		if _, err := newVault(command{}); err != invalid {
			t.Fatal("invalid configuration")
		}
	}
	t.Setenv("API_KEY", strings.Repeat("x", 32))
	t.Setenv("CLI_COMMAND", "/synthetic")
	t.Setenv("CLI_STATE", t.TempDir())
	t.Setenv("CLI_ARGS", "[]")
	if run() != invalid {
		t.Fatal("missing database")
	}
	if _, err := connect("://invalid", strings.Repeat("A", 43)+"="); err != storage {
		t.Fatal("malformed DSN")
	}
}

func TestDatabaseIsolation(t *testing.T) {
	path, _ := filepath.Abs("fake.sh")
	ctx := context.Background()
	v := testVault(t, command{path, t.TempDir(), nil})
	current, _ := v.account(ctx)
	state := Account{ID: 1, Generation: newID(), Phase: "authenticated"}
	child, _ := v.home(current)
	defer os.RemoveAll(child.state)
	if v.replace(ctx, current.Generation, state) != nil {
		t.Fatal(storage)
	}
	if _, err := v.Run(ctx, "hotword"); err != credentials {
		t.Fatal("did not reject missing session")
	}
	if a, _ := v.account(ctx); a.Phase != "expired" {
		t.Fatal("incomplete refresh retained")
	}
	current, _ = v.account(ctx)
	for _, pair := range [][2]string{
		{`{"adapter":{"device_token":"demo"}}`, `{"session":null}`},
		{`{"device_token":"sample","nested":{"device_token":"other"}}`, `{"test":true}`},
	} {
		for i, file := range v.files {
			os.WriteFile(filepath.Join(child.state, file), []byte(pair[i]), 0600)
		}
		if _, err := v.capture(ctx, child, state.Generation); err != credentials {
			t.Fatal("incomplete pair")
		}
	}
	os.WriteFile(filepath.Join(child.state, "a.json"), []byte(`{"adapter":{"device_token":"sample"}}`), 0600)
	sealed, e := v.capture(ctx, child, state.Generation)
	if e != nil {
		t.Fatal(e)
	}
	state.Sealed = sealed
	if v.replace(ctx, current.Generation, state) != nil {
		t.Fatal(storage)
	}
	if _, err := v.Run(ctx, "unsupported"); err != failed {
		t.Fatal("unexpected adapter success")
	}
	temp, err := v.home(state)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(temp.state)
	for _, file := range v.files {
		info, err := os.Stat(filepath.Join(temp.state, file))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("unsafe file permissions")
		}
	}
	if _, err = v.capture(ctx, command{state: "/nonexistent-synthetic"}, state.Generation); err != credentials {
		t.Fatal("invalid root")
	}
	if _, err = v.home(Account{Generation: newID(), Sealed: state.Sealed}); err != credentials {
		t.Fatal("cross-generation recovery")
	}
	stale := loginSession{store: v, cli: v, gate: make(chan struct{}, 1)}
	pending := Account{Phase: "awaiting", Generation: newID(), Deadline: time.Now().Add(time.Minute)}
	if v.replace(ctx, state.Generation, pending) != nil {
		t.Fatal(storage)
	}
	if out, e := stale.check(ctx, loginInput{}); e != nil || out["status"] != "expired" {
		t.Fatal("lost authorization channel")
	}
	if _, e := stale.check(ctx, loginInput{"retry", true}); e != nil {
		t.Fatal(e)
	}
	<-stale.done
	if _, e := stale.check(ctx, loginInput{"retry", true}); e != invalid {
		t.Fatal("unnecessary retry")
	}
	if stale.finish(ctx, pending, "authenticated", sealed)["status"] != "failed" {
		t.Fatal("stale completion")
	}
	v.cmd.state = "/missing-synthetic-home"
	if _, err := v.home(state); err != credentials {
		t.Fatal("invalid base directory")
	}
	if _, err := stale.check(ctx, loginInput{"reauthorize", true}); err != credentials {
		t.Fatal("unavailable home")
	}
	b := service{runner: v, db: v.database}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := b.prepare(canceled, purchase{"demo", 1}); err != storage {
		t.Fatal("canceled selection")
	}
	if _, err := b.confirm(canceled, confirmation{ID: "demo"}); err != storage {
		t.Fatal("canceled confirmation")
	}
	if _, err := b.search(canceled, input{Keyword: "sample", City: 1, Lat: new(float64), Lng: new(float64)}); err != storage {
		t.Fatal("canceled search")
	}
	if _, err := v.Run(canceled, "hotword"); err != storage {
		t.Fatal("storage failure")
	}
}

func TestInterruptedAuthorization(t *testing.T) {
	path, _ := filepath.Abs("fake.sh")
	v := testVault(t, command{path, t.TempDir(), nil})
	ctx := context.Background()
	cli := NewMockrunner(gomock.NewController(t))
	l := loginSession{cli: cli, store: v, gate: make(chan struct{}, 1)}
	if _, err := l.check(ctx, loginInput{}); err != nil {
		t.Fatal(err)
	}
	<-l.done
	id, _ := v.account(ctx)
	bound := context.WithValue(ctx, accountKey{}, id.Generation)
	cli.EXPECT().Run(bound, "get-token").Return(reply{}, nil)
	cli.EXPECT().Run(bound, "check-login").Return(reply{}, loginRequired)
	if res, err := l.check(ctx, loginInput{}); err != nil || res["status"] != "expired" {
		t.Fatal("online rejection not surfaced")
	}
	expired, err := v.account(ctx)
	if err != nil || expired.Phase != "expired" || expired.Generation == id.Generation || len(expired.Sealed) != 0 {
		t.Fatal("runner rejection did not revoke credentials")
	}
	if _, err := l.check(ctx, loginInput{"retry", true}); err != nil {
		t.Fatal(err)
	}
	if err := v.expireAuthenticated(ctx, id.Generation); err != nil {
		t.Fatal(err)
	}
	l.cancel()
	<-l.done
	if outcome, err := l.check(ctx, loginInput{}); err != nil || outcome["status"] != "expired" {
		t.Fatal("worker did not stop")
	}
	if _, err := l.check(ctx, loginInput{"retry", true}); err != nil {
		t.Fatal(err)
	}
	<-l.done
	a, _ := v.account(ctx)
	child, err := v.home(a)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(child.state)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if l.verify(canceled, child, a)["status"] != "expired" {
		t.Fatal("deadline verification")
	}
	if _, e := v.Run(ctx, "get-token"); e != loginRequired {
		t.Fatal("expired credentials available")
	}
	if _, e := l.check(ctx, loginInput{"reauthorize", false}); e != invalid {
		t.Fatal("missing explicit confirmation")
	}
	if _, e := v.account(canceled); e != storage {
		t.Fatal("database unavailable")
	}
	if _, e := l.start(canceled, a); e != storage {
		t.Fatal("uncommitted authorization")
	}
}
