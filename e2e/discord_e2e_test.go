//go:build e2e

// Package e2e は purrmit の Discord 連携を、実際の noticord サーバーに対して
// 通しで確かめる E2E テストを置く。通常の `go test ./...` からは e2e ビルドタグで
// 外してあり、実行手順は e2e/README.md にある。
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nananek/purrmit/internal/approval"
	"github.com/nananek/purrmit/internal/config"
	"github.com/nananek/purrmit/internal/discord"
	"github.com/nananek/purrmit/internal/executor"
	"github.com/nananek/purrmit/internal/protocol"
)

const (
	adminUsername = "admin"
	botName       = "purrmit-e2e"
	channelName   = "purrmit-e2e"
	sessionCookie = "__Host-noticord_session"
)

// newAdminLogin はテスト用の noticord に設定する管理者のログイン値を作る。
// インスタンスはテストの間だけ動くが、固定の値は書かず毎回作り直す。
func newAdminLogin(t *testing.T) string {
	t.Helper()
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("管理者のログイン値を作れません: %v", err)
	}
	return hex.EncodeToString(b[:])
}

// lockedBuffer は noticord のログをテストから読めるようにする。
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// copyTree は noticord のソースをテスト用の一時ディレクトリへ写す。
// .git は要らないので写さない。
func copyTree(t *testing.T, dst, src string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == ".tmp") {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("noticord のコピーに失敗しました: %v", err)
	}
}

// buildNoticord は NOTICORD_DIR の noticord を一時ディレクトリへ写し、
// モーダル submit を送れるようにするパッチを当ててビルドする。
// ビルドしたバイナリのパスを返す。
func buildNoticord(t *testing.T) string {
	t.Helper()
	src := os.Getenv("NOTICORD_DIR")
	if src == "" {
		t.Fatal("NOTICORD_DIR に noticord のチェックアウトを指定してください")
	}
	work := t.TempDir()
	tree := filepath.Join(work, "noticord")
	copyTree(t, tree, src)

	patch, err := filepath.Abs(filepath.Join("patches", "noticord-modal-submit.patch"))
	if err != nil {
		t.Fatal(err)
	}
	apply := exec.Command("git", "apply", "--whitespace=nowarn", patch)
	apply.Dir = tree
	if out, err := apply.CombinedOutput(); err != nil {
		t.Fatalf("noticord へのパッチ適用に失敗しました: %v\n%s", err, out)
	}

	bin := filepath.Join(work, "noticord-admin")
	build := exec.Command("go", "build", "-o", bin, "./cmd/admin")
	build.Dir = tree
	build.Env = os.Environ()
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("noticord のビルドに失敗しました: %v\n%s", err, out)
	}
	return bin
}

// noticord はテスト用に起動した noticord サーバーと、その管理 API を呼ぶための状態を持つ。
type noticord struct {
	t        *testing.T
	base     string
	client   *http.Client
	cookie   *http.Cookie
	botToken string
	logs     *lockedBuffer
}

// startNoticord は noticord をテスト用のポートと DB で起動し、ヘルスチェックが通るまで待つ。
func startNoticord(t *testing.T, bin, loginValue string) *noticord {
	t.Helper()

	hashCmd := exec.Command(bin, "hash-password")
	hashCmd.Stdin = strings.NewReader(loginValue + "\n")
	hashOut, err := hashCmd.Output()
	if err != nil {
		t.Fatalf("hash-password に失敗しました: %v", err)
	}
	line := strings.TrimSpace(string(hashOut))
	if !strings.HasPrefix(line, "NOTICORD_ADMIN_PASSWORD_HASH='") || !strings.HasSuffix(line, "'") {
		t.Fatalf("hash-password の出力を解釈できません: %q", line)
	}
	passwordHash := strings.TrimSuffix(strings.TrimPrefix(line, "NOTICORD_ADMIN_PASSWORD_HASH='"), "'")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	dir := t.TempDir()
	logs := &lockedBuffer{}
	cmd := exec.Command(bin)
	cmd.Dir = dir
	env := make([]string, 0, len(os.Environ())+8)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "NOTICORD_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"NOTICORD_LISTEN="+addr,
		"NOTICORD_DB="+filepath.Join(dir, "noticord.db"),
		"NOTICORD_INGEST_SOCKET="+filepath.Join(dir, "ingest.sock"),
		"NOTICORD_ADMIN_USERNAME="+adminUsername,
		"NOTICORD_ADMIN_PASSWORD_HASH="+passwordHash,
		"NOTICORD_VAPID_SUBJECT=mailto:purrmit-e2e@example.com",
	)
	cmd.Env = env
	cmd.Stdout = logs
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("noticord を起動できません: %v", err)
	}
	waited := make(chan struct{})
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-waited:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-waited
		}
	})
	go func() {
		_ = cmd.Wait()
		close(waited)
	}()

	n := &noticord{
		t:      t,
		base:   "http://" + addr,
		client: &http.Client{Timeout: 15 * time.Second},
		logs:   logs,
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		select {
		case <-waited:
			t.Fatalf("noticord が起動直後に終了しました:\n%s", logs.String())
		default:
		}
		resp, err := n.client.Get(n.base + "/healthz")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return n
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("noticord のヘルスチェックが通りません:\n%s", logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (n *noticord) do(method, path string, body any, bearer string) (int, []byte) {
	n.t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			n.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, n.base+path, reader)
	if err != nil {
		n.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	} else if n.cookie != nil {
		req.AddCookie(n.cookie)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		n.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

// botDo は Bot のトークンで Discord 互換 API を呼ぶ。
func (n *noticord) botDo(method, path string, body any) (int, []byte) {
	n.t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			n.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, n.base+path, reader)
	if err != nil {
		n.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bot "+n.botToken)
	resp, err := n.client.Do(req)
	if err != nil {
		n.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func (n *noticord) login(loginValue string) {
	n.t.Helper()
	data, err := json.Marshal(map[string]string{"username": adminUsername, "password": loginValue})
	if err != nil {
		n.t.Fatal(err)
	}
	resp, err := n.client.Post(n.base+"/api/login", "application/json", bytes.NewReader(data))
	if err != nil {
		n.t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		n.t.Fatalf("login: HTTP %d %s\n%s", resp.StatusCode, body, n.logs.String())
	}
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie {
			n.cookie = &http.Cookie{Name: c.Name, Value: c.Value}
			return
		}
	}
	n.t.Fatalf("login: セッションの Cookie が返りませんでした: %v", resp.Cookies())
}

// createBot は Bot を作成してトークンを発行する。
func (n *noticord) createBot(name string) {
	n.t.Helper()
	code, data := n.do(http.MethodPost, "/api/bots", map[string]string{"name": name}, "")
	if code != http.StatusOK {
		n.t.Fatalf("create bot: HTTP %d %s", code, data)
	}
	var out struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		n.t.Fatal(err)
	}
	if out.Token == "" {
		n.t.Fatalf("create bot: トークンが返りませんでした: %s", data)
	}
	n.botToken = out.Token
}

// ensureChannel はテストに使うチャンネルの ID を返す。無ければ作る。
func (n *noticord) ensureChannel(name string) string {
	n.t.Helper()
	code, data := n.do(http.MethodGet, "/api/channels", nil, "")
	if code != http.StatusOK {
		n.t.Fatalf("list channels: HTTP %d %s", code, data)
	}
	var channels []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &channels); err != nil {
		n.t.Fatal(err)
	}
	for _, c := range channels {
		if c.Name == name {
			return c.ID
		}
	}
	code, data = n.do(http.MethodPost, "/api/channels", map[string]string{"name": name}, "")
	if code != http.StatusOK {
		n.t.Fatalf("create channel: HTTP %d %s", code, data)
	}
	var created struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := json.Unmarshal(data, &created); err != nil {
		n.t.Fatal(err)
	}
	if created.Channel.ID == "" {
		n.t.Fatalf("create channel: ID が返りませんでした: %s", data)
	}
	return created.Channel.ID
}

// restMessage は Discord 互換 API が返すメッセージのうち、テストで見る項目だけを持つ。
type restMessage struct {
	ID         string              `json:"id"`
	Content    string              `json:"content"`
	Embeds     []discord.Embed     `json:"embeds"`
	Components []discord.Component `json:"components"`
}

func (n *noticord) messages(channelID string) []restMessage {
	n.t.Helper()
	code, data := n.botDo(http.MethodGet, "/api/v10/channels/"+channelID+"/messages?limit=100", nil)
	if code != http.StatusOK {
		n.t.Fatalf("list messages: HTTP %d %s", code, data)
	}
	var ms []restMessage
	if err := json.Unmarshal(data, &ms); err != nil {
		n.t.Fatalf("list messages: %v", err)
	}
	return ms
}

func hasCustomID(comps []discord.Component, id string) bool {
	for _, c := range comps {
		if c.CustomID == id {
			return true
		}
		if hasCustomID(c.Components, id) {
			return true
		}
	}
	return false
}

func embedTitle(m restMessage) string {
	if len(m.Embeds) == 0 {
		return ""
	}
	return m.Embeds[0].Title
}

func embedField(m restMessage, name string) (string, bool) {
	if len(m.Embeds) == 0 {
		return "", false
	}
	for _, f := range m.Embeds[0].Fields {
		if f.Name == name {
			return f.Value, true
		}
	}
	return "", false
}

// waitMessage は条件に合うメッセージがチャンネルに現れるまで待つ。
func (n *noticord) waitMessage(channelID, what string, match func(restMessage) bool) restMessage {
	n.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var last []restMessage
	for {
		last = n.messages(channelID)
		for _, m := range last {
			if match(m) {
				return m
			}
		}
		if time.Now().After(deadline) {
			dump, _ := json.Marshal(last)
			n.t.Fatalf("%s: 条件に合うメッセージが現れません\nmessages: %s\nnoticord logs:\n%s", what, dump, n.logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// interact は noticord のクライアント API でメッセージのボタンを押す。
func (n *noticord) interact(messageID, customID string) (int, string) {
	n.t.Helper()
	code, data := n.do(http.MethodPost, "/api/messages/"+messageID+"/interact", map[string]string{"custom_id": customID}, "")
	return code, string(data)
}

// interactWhenConnected は Bot の Gateway がつながるまでボタン押下を試し直す。
func (n *noticord) interactWhenConnected(messageID, customID string) {
	n.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		code, body := n.interact(messageID, customID)
		if code == http.StatusOK {
			return
		}
		if code == http.StatusServiceUnavailable && strings.Contains(body, "bot_not_connected") && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		n.t.Fatalf("interact %s: HTTP %d %s\nnoticord logs:\n%s", customID, code, body, n.logs.String())
	}
}

// modalSubmit は noticord のクライアント API でモーダルの回答を送る。
// noticord のクライアント API は type 3 (MESSAGE_COMPONENT) しか作れないため、
// パッチで足した type 5 (MODAL_SUBMIT) と data を送る。
func (n *noticord) modalSubmit(messageID, modalCustomID, value string) (int, string) {
	n.t.Helper()
	data := map[string]any{
		"custom_id": modalCustomID,
		"components": []map[string]any{{
			"type": discord.ComponentActionRow,
			"components": []map[string]any{{
				"type":      discord.ComponentTextInput,
				"custom_id": "question",
				"value":     value,
			}},
		}},
	}
	code, body := n.do(http.MethodPost, "/api/messages/"+messageID+"/interact", map[string]any{
		"custom_id": modalCustomID,
		"type":      discord.InteractionTypeModalSubmit,
		"data":      data,
	}, "")
	return code, string(body)
}

// resolvedGate は承認キューの OnResolved を一時的に止めるためのゲート。
// 止めている間にメッセージのボタンが残ったまま二重回答を送る。
type resolvedGate struct {
	entered chan struct{}
	release chan struct{}
}

func TestDiscordApprovalFlowWithNoticord(t *testing.T) {
	bin := buildNoticord(t)
	loginValue := newAdminLogin(t)
	n := startNoticord(t, bin, loginValue)
	n.login(loginValue)
	n.createBot(botName)
	channelID := n.ensureChannel(channelName)

	client, err := discord.NewClient(n.base, n.botToken)
	if err != nil {
		t.Fatal(err)
	}

	var (
		gateMu sync.Mutex
		gates  = map[string]*resolvedGate{}
		svc    *discord.Service
	)
	blockOnResolved := func(id string) *resolvedGate {
		g := &resolvedGate{entered: make(chan struct{}), release: make(chan struct{})}
		gateMu.Lock()
		gates[id] = g
		gateMu.Unlock()
		return g
	}

	runner := executor.NewRunner()
	queue := approval.New(approval.Options{
		MaxPending:      8,
		ApprovalTimeout: 5 * time.Minute,
		Start: func(sub approval.Submission) (executor.Handle, error) {
			return runner.Start(executor.Spec{
				TargetName: sub.Snapshot.Target,
				Target:     sub.Target,
				Command:    sub.ExecCommand,
				Cwd:        sub.EffectiveCwd,
				Timeout:    time.Duration(sub.Snapshot.TimeoutSec) * time.Second,
			})
		},
		OnNewPending: func(e approval.Entry) {
			svc.OnPending(e)
		},
		OnResolved: func(e approval.Entry, res approval.Resolution) {
			gateMu.Lock()
			g := gates[e.ID]
			gateMu.Unlock()
			if g != nil {
				close(g.entered)
				<-g.release
			}
			svc.OnResolved(e, res)
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc = discord.NewService(client, channelID, queue, false, log.New(os.Stderr, "e2e purrmit discord: ", log.LstdFlags))
	svc.Start(ctx)
	defer svc.Close()

	submit := func(t *testing.T, id, explanation, command string) *approval.Pending {
		t.Helper()
		p, err := queue.Submit(approval.Submission{
			ID: id,
			Snapshot: protocol.Snapshot{
				Kind:        protocol.KindCommand,
				Explanation: explanation,
				Target:      "local",
				Command:     command,
				TimeoutSec:  30,
			},
			ExecCommand: command,
			Target:      config.Target{Type: "local"},
		})
		if err != nil {
			t.Fatalf("submit %s: %v", id, err)
		}
		return p
	}

	t.Run("承認と二重回答の後着", func(t *testing.T) {
		n.t = t
		const (
			id          = "e2e-allow-0001"
			explanation = "E2E: 承認の確認"
			command     = "echo approved"
		)
		pending := submit(t, id, explanation, command)
		msg := n.waitMessage(channelID, "承認待ちの投稿", func(m restMessage) bool {
			return hasCustomID(m.Components, "purrmit:v1:approve:"+id)
		})
		if got := embedTitle(msg); got != "purrmit 承認依頼" {
			t.Fatalf("承認待ちの埋め込みのタイトル = %q, want %q", got, "purrmit 承認依頼")
		}
		if len(msg.Embeds) == 0 || msg.Embeds[0].Description != explanation {
			t.Fatalf("説明が埋め込みに入っていません: %+v", msg.Embeds)
		}
		if v, ok := embedField(msg, "コマンド"); !ok || v != command {
			t.Fatalf("コマンドのフィールド = %q (ok=%v), want %q", v, ok, command)
		}
		for _, want := range []string{"purrmit:v1:approve:" + id, "purrmit:v1:deny:" + id, "purrmit:v1:question:" + id} {
			if !hasCustomID(msg.Components, want) {
				t.Fatalf("ボタン %q が投稿にありません: %+v", want, msg.Components)
			}
		}

		g := blockOnResolved(id)
		n.interactWhenConnected(msg.ID, "purrmit:v1:approve:"+id)
		select {
		case <-g.entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("承認の解決が承認キューに届きません\nnoticord logs:\n%s", n.logs.String())
		}

		// 解決済みのメッセージに後から拒否を送る。ボタンはまだ残っているので
		// noticord は interaction を配送し、purrmit が後着を拒否する。
		code, body := n.interact(msg.ID, "purrmit:v1:deny:"+id)
		if code != http.StatusOK {
			t.Fatalf("後着のボタン押下: HTTP %d %s", code, body)
		}
		n.waitMessage(channelID, "後着を断る返答", func(m restMessage) bool {
			return m.Content == "この依頼はすでに終了しています"
		})
		if err := queue.Decide(id, approval.DecisionDeny, ""); !errors.Is(err, approval.ErrNotPending) {
			t.Fatalf("後着の判断: err = %v, want ErrNotPending", err)
		}

		close(g.release)
		select {
		case out := <-pending.Outcome:
			if out.Kind != approval.OutcomeAllow {
				t.Fatalf("結果 = %v, want OutcomeAllow", out.Kind)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("承認の結果が届きません")
		}
		final := n.waitMessage(channelID, "承認済みへの更新", func(m restMessage) bool {
			return m.ID == msg.ID && embedTitle(m) == "承認依頼（承認済み）" && len(m.Components) == 0
		})
		if len(final.Components) != 0 {
			t.Fatalf("解決後のメッセージにボタンが残っています: %+v", final.Components)
		}
		if v, ok := embedField(final, "結果"); !ok || v != "承認済み" {
			t.Fatalf("結果のフィールド = %q (ok=%v), want %q", v, ok, "承認済み")
		}
	})

	t.Run("拒否", func(t *testing.T) {
		n.t = t
		const (
			id          = "e2e-deny-0002"
			explanation = "E2E: 拒否の確認"
		)
		pending := submit(t, id, explanation, "echo denied")
		msg := n.waitMessage(channelID, "拒否の承認待ちの投稿", func(m restMessage) bool {
			return hasCustomID(m.Components, "purrmit:v1:deny:"+id)
		})
		n.interactWhenConnected(msg.ID, "purrmit:v1:deny:"+id)
		select {
		case out := <-pending.Outcome:
			if out.Kind != approval.OutcomeDeny {
				t.Fatalf("結果 = %v, want OutcomeDeny", out.Kind)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("拒否の結果が届きません")
		}
		final := n.waitMessage(channelID, "拒否済みへの更新", func(m restMessage) bool {
			return m.ID == msg.ID && embedTitle(m) == "承認依頼（拒否済み）" && len(m.Components) == 0
		})
		if len(final.Components) != 0 {
			t.Fatalf("解決後のメッセージにボタンが残っています: %+v", final.Components)
		}
	})

	t.Run("質問のモーダル", func(t *testing.T) {
		n.t = t
		const (
			id          = "e2e-question-0003"
			explanation = "E2E: 質問の確認"
			answer      = "このコマンドは何をしますか"
		)
		pending := submit(t, id, explanation, "echo question")
		msg := n.waitMessage(channelID, "質問の承認待ちの投稿", func(m restMessage) bool {
			return hasCustomID(m.Components, "purrmit:v1:question:"+id)
		})
		n.interactWhenConnected(msg.ID, "purrmit:v1:question:"+id)

		// purrmit は質問のボタンに type 9 (MODAL) で応答する。noticord 側に
		// モーダルの状態を外から確かめる口は無いので、応答が受理されたことは
		// purrmit のログにエラーが無いことで確かめる。
		time.Sleep(500 * time.Millisecond)
		code, body := n.modalSubmit(msg.ID, "purrmit:v1:modal:"+id, answer)
		if code != http.StatusOK {
			t.Fatalf("モーダルの送信: HTTP %d %s\nnoticord logs:\n%s", code, body, n.logs.String())
		}
		select {
		case out := <-pending.Outcome:
			if out.Kind != approval.OutcomeQuestion {
				t.Fatalf("結果 = %v, want OutcomeQuestion", out.Kind)
			}
			if out.Question != answer {
				t.Fatalf("質問 = %q, want %q", out.Question, answer)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("質問の結果が届きません")
		}
		final := n.waitMessage(channelID, "質問済みへの更新", func(m restMessage) bool {
			return m.ID == msg.ID && embedTitle(m) == "承認依頼（質問済み）" && len(m.Components) == 0
		})
		if len(final.Components) != 0 {
			t.Fatalf("解決後のメッセージにボタンが残っています: %+v", final.Components)
		}
		if v, ok := embedField(final, "結果"); !ok || !strings.Contains(v, answer) {
			t.Fatalf("結果のフィールド = %q (ok=%v), want it to contain %q", v, ok, answer)
		}
	})

	// 承認したコマンドの終了を待ってから noticord を止める。
	deadline := time.Now().Add(10 * time.Second)
	for len(queue.Running()) > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
}
