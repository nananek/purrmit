# purrmit

purrmit は、クラウドエージェント（Muse など）にローカルマシンや本番サーバーでシェルコマンドを実行させる前に、コマンドごとの説明とユーザーの認可を必須にする SSH ゲートウェイです。エージェントは Tailscale 経由で接続します。ユーザーは手元の端末で内容を確認してから認可します。実行されるのは、認可した 1 件だけです。

現時点では設計のみで、実装はまだありません。

## できること

- **説明のない依頼は実行しません。** エージェントはコマンドごとに説明を付けて依頼します。
- **ユーザーがコマンド全文を確認して認可します。** `purrmit console` を開いた端末に、説明、ターゲット、cwd、実際に実行されるコマンド全文を表示します。10 分応答がなければ自動拒否します。
- **認可・拒否に加えて、質問を返せます。** 質問を返すとその依頼は実行せずに終了します。エージェントは説明やコマンドを修正して、新しい依頼を出し直します。
- **実行中のコマンドを Ctrl+C で中断できます。** 認可した後でも、実行中の一覧で選んだコマンドに SIGINT を送れます。`local` ではプロセスグループに届きます。SSH ターゲットでは接続を切り、リモート側の停止は保証されません。
- **認可は毎回 1 件ずつです。** 恒久許可やセッション中の自動許可はなく、同じコマンドでも毎回認可が必要です。

## コマンドの実行場所

purrmit は、コマンドを実行する場所を「ターゲット」と呼びます。設定の `targets` に名前を付けて登録し、エージェントはその名前を指定します。登録できるのは次の 2 種類です。

- `type: "local"`: purrmit が動いている手元のマシン（ゲートウェイ）で実行します。実行ユーザーは purrmit を動かしているユーザーです。手元の ssh-agent や gpg-agent、接続したデバイスを使えます。
- `type: "ssh"`: SSH でログインするマシンで実行します。本番サーバーなどを想定しています。接続には `~/.ssh/config` と ssh-agent を使います。実行ユーザーは SSH の接続ユーザーです。

## 仕組み

purrmit は Tailscale のノード機能を内蔵し、自分自身が tailnet のノードになります。ホストの Tailscale や tailscaled、TUN、root 権限は使いません。ホストのポートも開かず、tailnet の中だけで待ち受けます。

エージェントの接続は、Tailscale のノードタグと SSH 公開鍵の 2 段階で確認します。`local` のコマンドはゲートウェイのユーザー権限で動くので、手元の ssh-agent や gpg-agent、接続したデバイスを使えます。SSH で接続するマシンの認証に ssh-agent の鍵を使う場合も、鍵はゲートウェイ側で使われ、そのマシンへ転送されません。コマンドはサンドボックスで隔離されません。

## 必要なもの（予定）

- Linux
- Tailscale の tailnet と ACL、タグ付き auth key
- OpenSSH クライアント（`ssh`）。SSH ターゲットを使う場合のみ
- 手元のデバイスを使う場合は、pcscd や gpg-agent、ssh-agent など、そのデバイスを扱う環境
- デスクトップ通知を使う場合は `notify-send` などのコマンド

## セットアップ（実装後の予定）

### Tailscale を用意する

1. エージェントのノードに `tag:muse-agent`、ゲートウェイに `tag:muse-use` のようなタグを付けます。
2. tailnet の ACL で、エージェントのタグからゲートウェイのタグの `listen_port`（既定 443）への通信だけを許可します。
3. ゲートウェイ用のタグ付き auth key を発行し、0600 のファイルに 1 行で置きます。

```sh
install -m 600 /dev/null ~/.config/purrmit/tailscale-authkey
# エディタで tskey-auth-... を 1 行書く
```

auth key は初回の参加にだけ使います。参加するとノード状態が `state_dir` に保存されるので、auth key ファイルは削除して構いません。ファイルの権限が 0600 または 0400 でない場合は起動しません。

### エージェントの SSH 公開鍵を置く

`~/.config/purrmit/authorized_keys` に、エージェントが使う SSH 公開鍵を OpenSSH 形式で書きます。ここに登録した鍵と、SSH ユーザー名 `ssh_user`（既定は `purrmit`）の両方が一致しないと接続できません。

### 設定ファイルを書く

`~/.config/purrmit/config.json` に設定を書きます。`-config` で別のパスを指定することもできます。未知のフィールドがあると起動時にエラーになります。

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
  "max_connections": 16,
  "max_pending": 32,
  "notify_command": ["notify-send", "purrmit", "承認待ちのコマンドがあります"],
  "targets": {
    "local": { "type": "local" },
    "prod": { "type": "ssh", "destination": "deploy@prod.example" },
    "staging": { "type": "ssh", "destination": "staging", "port": 2222 }
  }
}
```

### 設定項目

| フィールド | 既定値 | 内容 |
| --- | --- | --- |
| `tailscale.hostname` | `"purrmit"` | tailnet 上のノード名。`<hostname>.<tailnet>.ts.net` になる |
| `tailscale.auth_key_file` | `~/.config/purrmit/tailscale-authkey` | タグ付き auth key を 1 行書いた 0600 または 0400 のファイル。初回参加に必要。ノード状態があれば省略・削除できる |
| `tailscale.state_dir` | `~/.local/state/purrmit/tsnet` | ノード状態の保存先（0700）。秘密情報を含む |
| `tailscale.tags` | `[]` | ノードに付けるタグ。ACL の `tagOwners` と auth key の権限に従う |
| `tailscale.allowed_tags` | なし（必須） | 接続を許可するエージェントのタグ。1 件以上 |
| `tailscale.listen_port` | `443` | tailnet 上で待ち受けるポート（1〜65535）。ACL の宛先ポートと一致させる |
| `ssh_user` | `"purrmit"` | SSH 接続で受け付けるユーザー名 |
| `authorized_keys_file` | `~/.config/purrmit/authorized_keys` | エージェントの公開鍵を OpenSSH 形式で並べたファイル |
| `state_dir` | `~/.local/state/purrmit` | ホスト鍵と監査ログの置き場（0700） |
| `approval_timeout_sec` | `600` | 認可待ちの上限（秒）。60〜3600 |
| `default_exec_timeout_sec` | `300` | `timeout_sec` を省略したときの実行上限（秒） |
| `max_exec_timeout_sec` | `3600` | `timeout_sec` に指定できる最大値（秒） |
| `max_connections` | `16` | 同時に受け付ける SSH 接続数 |
| `max_pending` | `32` | 承認待ちにできるリクエスト数 |
| `notify_command` | なし | 待ちリクエストが増えたときに実行する引数配列。シェルは介さない。任意 |
| `targets` | なし（必須） | 実行場所の定義。最低 1 件 |

`targets` には次の 2 種類を書けます。ターゲット名には英数字・ハイフン・アンダースコアを使えます。先頭の文字は英数字にしてください。

- `type: "local"`: 手元のマシン（ゲートウェイ）で実行します。手元の ssh-agent や gpg-agent、接続したデバイスを使うコマンドに使えます。任意で既定の `cwd` を指定できます。
- `type: "ssh"`: SSH でログインするマシンで実行します。`destination` に `user@host` または `~/.ssh/config` のホスト別名を書きます。任意で `port`（1〜65535）と既定の `cwd` を指定できます。先頭が `-` の値や、空白・制御文字・NUL を含む値は使えません。

### 起動する

ゲートウェイ上で `purrmit serve` を systemd user unit として常駐させます。認可コンソールは同じホストの端末で `purrmit console` として開きます。ログインしていない間も動かす場合は `loginctl enable-linger` を使います。

purrmit は起動したシェルの環境変数をそのまま引き継ぎ、`local` で実行するコマンドにも渡します。`SSH_AUTH_SOCK`、`GNUPGHOME`、`XDG_RUNTIME_DIR`、D-Bus などがそのまま見えるので、pinentry のダイアログはデスクトップに表示されます。systemd user unit から起動する場合は、`systemctl --user import-environment` などで対話シェルの環境を unit に取り込んでください。

## 認可コンソールの操作

認可コンソールは全画面の TUI です。上部に待ちリクエストと実行中の一覧、中央に選んだ項目の詳細（説明、実行場所、cwd、コマンド全文）、下部に状態メッセージとキー操作の案内を同時に表示します。長いコマンドは中央の領域でスクロールして全文を確認できます。

| キー | 動作 |
| --- | --- |
| `Tab` / `↑` `↓` | 待ちリクエストの一覧と実行中の一覧を切り替え、項目を選ぶ |
| `y` | 選んだ待ちリクエストを 1 回だけ認可する |
| `n` | 選んだ待ちリクエストを拒否する |
| `r` | 理由を 1 行入力して拒否する |
| `q` | エージェントへ質問を 1 行で返す。コマンドは実行せず、このリクエストは終了する |
| `Ctrl+C` | 実行中一覧で選んだコマンドに SIGINT を送る。`local` ではプロセスグループに送り、SSH ターゲットでは接続を切る。コンソールは閉じない |
| `Esc` | コンソールを閉じる。待ちリクエストはデーモンに残り、時間切れで自動拒否される |
| `?` | キー操作の説明を表示する |

`q` で質問を返すと、エージェントはその質問に対する回答や、修正した説明を添えて新しいリクエストを送り直します。新しいリクエストにも、改めて説明と認可が必要です。

認可したコマンドは実行中の一覧に移ります。`Ctrl+C` は選んだ実行中コマンドにだけ SIGINT を送ります。SSH ターゲットでは接続を切るだけなので、リモート側のコマンドがすぐに止まるとは限りません。

## 監査ログ

`~/.local/state/purrmit/audit.jsonl`（0600）に、リクエスト、判断、実行結果を 1 行 1 JSON で記録します。コマンドと説明も含まれるので、秘密情報が入っていないか確認してから共有してください。コマンドの出力本文は記録しません。ログは 10 MiB で 5 世代までローテーションします。

## 注意

- 説明はエージェントが書く文章です。purrmit はその真偽を確かめられません。認可する前に、説明だけでなくコマンド全文、ターゲット、cwd を確認してください。
- コマンドはサンドボックスで隔離されません。`local` ではゲートウェイのユーザー権限で、手元のファイルや接続したデバイスにも触れられます。SSH ターゲットでは接続ユーザーの権限で動きます。
- 接続したデバイスの確認（タッチや PIN など）は OS やエージェントが求めます。purrmit の認可画面の操作だけでは、デバイス側の確認は済みません。
- 標準入力と PTY は使えません。デスクトップの pinentry は起動シェルの環境を引き継ぐのでそのまま表示されますが、端末で PIN を入力する設定の場合は PTY がないため動きません。
- `Ctrl+C` で送るのは SIGINT です。SIGINT を無視するコマンドは止まらず、実行時間の上限（`timeout_sec`）まで動き続けます。
- auth key ファイルと `tailscale.state_dir` のノード状態には秘密が入ります。権限を崩さず、バックアップの扱いにも注意してください。
- tailnet 経由でしか届かない SSH ターゲットは v1 では扱えません。ゲートウェイの通常のネットワークから届くホストを指定してください。

## ドキュメント

- クラウドエージェント向け: [docs/cloud-agent.md](docs/cloud-agent.md) — 接続方法、リクエストと応答の形式、質問・拒否・時間切れの扱い
- 実装・保守向け: [docs/design.md](docs/design.md) — アーキテクチャ、認可の状態遷移、脅威モデル、実装計画
- 実装・保守向け: [docs/decisions.md](docs/decisions.md) — 技術選定と却下した案

## ライセンス

[MIT](LICENSE)
