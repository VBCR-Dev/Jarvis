package app

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// Compile-time assertion that *computer.Client satisfies AXUpdateSource
// directly without changing the AXUpdateSource interface.
var _ AXUpdateSource = (*computer.Client)(nil)

func writeFakeBrokerScript(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell broker fixture requires unix")
	}
	path := filepath.Join(t.TempDir(), "fake-broker.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write fake broker: %v", err)
	}
	return path
}

func TestAttachAXSourceBindsComputerClientAndResolvesWaitForChange(t *testing.T) {
	broker := writeFakeBrokerScript(t, `
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  op=$(printf '%s' "$line" | sed -n 's/.*"op":"\([^"]*\)".*/\1/p')
  case "$op" in
    attach)
      printf '{"id":"%s","ok":true,"result":{"session_id":"sess-ax-1","epoch":1,"mode":"drive","surface":{"kind":"os_window","pid":4242,"window_id":99,"title":"Bank","process_identity":"4242:1:/bank","bounds":{"x":0,"y":0,"width":100,"height":80},"foreground":true,"scale":1},"window":{"pid":4242,"window_id":99,"title":"Bank","process_identity":"4242:1:/bank","bounds":{"x":0,"y":0,"width":100,"height":80},"foreground":true,"scale":1}}}\n' "$id"
      ;;
    subscribe_ax)
      printf '{"id":"%s","ok":true,"result":{"subscribed":true,"session_id":"sess-ax-1","epoch":1}}\n' "$id"
      printf '{"event":"ax_observation","session_id":"sess-ax-1","epoch":1,"observation":{"observation_id":"ax-obs-1","epoch":1,"captured_at_ms":1000,"tree_at_ms":1000,"mode":"semantic","complete":true,"surface":{"kind":"os_window","pid":4242,"window_id":99,"title":"Bank","process_identity":"4242:1:/bank","bounds":{"x":0,"y":0,"width":100,"height":80},"foreground":true,"scale":1},"nodes":[{"id":"n-balance","role":"text_field","name":"Balance","value":"$42.50","enabled":true,"editable":false,"actions":[],"handle":{"kind":"os_path","path":[0]}},{"id":"n-secret","role":"text_field","name":"Password","value":"super-secret","secure":true,"enabled":true,"editable":true,"actions":[],"handle":{"kind":"os_path","path":[1]}}]}}\n'
      ;;
    unsubscribe_ax)
      printf '{"id":"%s","ok":true,"result":{"subscribed":false,"session_id":"sess-ax-1","epoch":1}}\n' "$id"
      ;;
  esac
done
`)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := computer.Start(ctx, broker)
	if err != nil {
		t.Fatalf("computer.Start: %v", err)
	}
	defer func() { _ = client.Close() }()

	sess, err := client.Attach(ctx, "run-ax-1", 4242, nil)
	if err != nil {
		t.Fatalf("client.Attach: %v", err)
	}

	beforeVal := "$0.00"
	beforeFP := AXElementFingerprint([]computer.Node{
		{ID: "n-balance", Role: "text_field", Name: "Balance", Value: &beforeVal, Enabled: true},
	})

	surf := sess.EffectiveSurface()
	exec := &discoveryExecutor{
		desktop: client,
		session: sess,
		privacy: computer.PrivacyPolicy{
			Surface:  &surf,
			PID:      sess.Window.PID,
			WindowID: sess.Window.ID,
		},
	}
	exec.startAXWakeup(ctx)
	if !exec.axPushed {
		t.Fatal("expected exec.axPushed == true when attached to computer.Client")
	}

	waitCtx, waitCancel := context.WithTimeout(ctx, 2*time.Second)
	defer waitCancel()
	got, changed, err := exec.wakeup.WaitForChange(waitCtx, beforeFP, nil)
	if err != nil {
		t.Fatalf("WaitForChange: %v", err)
	}
	if !changed {
		t.Fatal("expected WaitForChange to detect AXElementFingerprint delta")
	}
	if got.ID != "ax-obs-1" {
		t.Fatalf("got observation ID %q, want ax-obs-1", got.ID)
	}
	// Verify computer.Sanitize ran before reaching AXWakeup: secure field value must be redacted/cleared.
	for _, n := range got.Nodes {
		if n.ID == "n-secret" && n.Value != nil && *n.Value == "super-secret" {
			t.Fatalf("expected computer.Sanitize to redact secure node value before AXWakeup")
		}
	}
}

func TestAttachAXSourceFallsBackGracefullyOnUnsupportedPlatform(t *testing.T) {
	broker := writeFakeBrokerScript(t, `
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  op=$(printf '%s' "$line" | sed -n 's/.*"op":"\([^"]*\)".*/\1/p')
  case "$op" in
    attach)
      printf '{"id":"%s","ok":true,"result":{"session_id":"sess-ax-2","epoch":1,"mode":"drive","surface":{"kind":"os_window","pid":4242,"window_id":99,"title":"Bank","process_identity":"4242:1:/bank","bounds":{"x":0,"y":0,"width":100,"height":80},"foreground":true,"scale":1},"window":{"pid":4242,"window_id":99,"title":"Bank","process_identity":"4242:1:/bank","bounds":{"x":0,"y":0,"width":100,"height":80},"foreground":true,"scale":1}}}\n' "$id"
      ;;
    subscribe_ax)
      printf '{"id":"%s","ok":false,"error":{"code":"unsupported_platform","message":"Accessibility push watcher is only supported on macOS","delivery":"not_sent"}}\n' "$id"
      ;;
  esac
done
`)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := computer.Start(ctx, broker)
	if err != nil {
		t.Fatalf("computer.Start: %v", err)
	}
	defer func() { _ = client.Close() }()

	sess, err := client.Attach(ctx, "run-ax-2", 4242, nil)
	if err != nil {
		t.Fatalf("client.Attach: %v", err)
	}

	surf := sess.EffectiveSurface()
	exec := &discoveryExecutor{
		desktop: client,
		session: sess,
		privacy: computer.PrivacyPolicy{
			Surface:  &surf,
			PID:      sess.Window.PID,
			WindowID: sess.Window.ID,
		},
	}
	exec.startAXWakeup(ctx)
	if exec.axPushed {
		t.Fatal("expected exec.axPushed == false when broker returns unsupported_platform")
	}
}
