# purrmit

permit（許可）と purr（ゴロゴロ）を組み合わせた名前の、SSH 認可ゲートウェイです。クラウドエージェント（Muse など）が Tailscale 越しにローカル環境へ入り、ローカルマシンや本番サーバーでシェルコマンドを実行する前に、すべてのコマンドへ説明を付けさせ、ユーザーがローカル端末で 1 回ずつ認可することを必須にします。

purrmit 自身が `tailscale.com/tsnet` で Tailscale ノードになるため、ホストの Tailscale や tailscaled は使いません。初回参加にはタグ付きの `ts_authkey` を 0600 のファイルで渡します。

現時点では設計のみで、実装はまだありません。

## 特徴（設計）

- **すべてのコマンドに説明と認可**: 説明のないリクエストは受け付けません。認可はコマンド 1 回ごとで、恒久許可やセッション中の自動許可は持ちません。認可・拒否に加えて、`q` でエージェントへ質問を返し、説明を補って再申請させることができます。
- **内蔵 Tailscale ノード**: `purrmit serve` は tsnet で自分自身が tailnet のノードになり、`ts_authkey` で参加します。ホストの tailscaled、TUN、root 権限は不要で、ホストのポートも開きません。待ち受けは tailnet の仮想ポートだけです。
- **Tailscale と SSH の二重認証**: 接続元ノードのタグを WhoIs で `allowed_tags` と照合し、さらに SSH 公開鍵認証を通します。シェル、PTY、ポート転送は受け付けません。
- **実行先はローカルと SSH 先**: 認可後、ゲートウェイ上で直接実行するか、ユーザーの `~/.ssh/config` と ssh-agent を使って対象ホストで実行します。
- **ローカル端末で認可**: `purrmit console` が説明、対象、cwd、実際に実行されるコマンド全文を表示します。10 分応答がなければ自動拒否します。
- **監査ログ**: リクエストと判断を 0600 の JSON Lines に残します。

## ドキュメント

- [docs/design.md](docs/design.md) — アーキテクチャ、tsnet 接続、SSH プロトコル、認可フロー、脅威モデル、実装計画
- [docs/decisions.md](docs/decisions.md) — 技術選定と却下した案

## 使い方（実装後の予定）

タグ付きの auth key（例: `tag:muse-use`）を 0600 のファイルに置きます。

```sh
install -m 600 /dev/null ~/.config/purrmit/tailscale-authkey
# エディタなどで tskey-auth-... を 1 行書く
```

設定ファイル `~/.config/purrmit/config.json` を置き、ゲートウェイ上で `purrmit serve` を systemd user unit として常駐させます。初回参加後はノード状態が `state_dir` に保存されるので、auth key ファイルは削除できます。認可コンソールは同じホストの端末で `purrmit console` として開きます。

```json
{
  "tailscale": {
    "hostname": "purrmit",
    "auth_key_file": "~/.config/purrmit/tailscale-authkey",
    "state_dir": "~/.local/state/purrmit/tsnet",
    "tags": ["tag:muse-use"],
    "allowed_tags": ["tag:muse-agent"],
    "listen_port": 443
  },
  "ssh_user": "purrmit",
  "authorized_keys_file": "~/.config/purrmit/authorized_keys",
  "state_dir": "~/.local/state/purrmit",
  "approval_timeout_sec": 600,
  "default_exec_timeout_sec": 300,
  "max_exec_timeout_sec": 3600,
  "notify_command": ["notify-send", "purrmit", "承認待ちのコマンドがあります"],
  "targets": {
    "local": { "type": "local" },
    "prod": { "type": "ssh", "destination": "deploy@prod.example" }
  }
}
```

Muse 側は、tailnet の MagicDNS 名でゲートウェイの SSH ポートへ接続し、exec のコマンド文字列 `request` と標準入力の JSON で依頼します。

```sh
ssh -T -p 443 purrmit@purrmit.<tailnet>.ts.net request <<'EOF'
{
  "target": "prod",
  "cwd": "/srv/app",
  "explanation": "デプロイ後のアプリの稼働状態と直近のログを確認します",
  "command": "systemctl is-active app && tail -n 20 /var/log/app.log"
}
EOF
```

応答は NDJSON で返ります。詳細は [docs/design.md](docs/design.md) を参照してください。

## 必要なもの（予定）

- Linux
- ビルドに Go 1.27 以降
- Tailscale の tailnet と ACL、タグ付き auth key
- OpenSSH クライアント（`ssh`）。SSH 先のターゲットを使う場合のみ
- デスクトップ通知を使う場合は `notify-send` などのコマンド

## ライセンス

[MIT](LICENSE)
