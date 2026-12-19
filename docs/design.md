# 設計書

## 目的

purrmit は、クラウドエージェント（Muse など）が Tailscale 越しにローカル環境へ入り、ローカルマシンや本番サーバーでシェルコマンドを実行するための SSH 認可ゲートウェイです。エージェントはコマンドごとに説明を添えて依頼し、ユーザーがローカル端末で内容を確認して、認可・拒否、または質問を返します。認可した 1 件だけを実行します。

認可の単位はコマンド 1 回です。説明のない依頼、拒否した依頼、質問を返した依頼、時間切れの依頼は実行しません。セッション中の自動許可や「今後常に許可」は持ちません。

purrmit は `tailscale.com/tsnet` を組み込み、自分自身で Tailscale ノードを持ちます。ホストの tailscaled や TUN、root 権限には依存せず、初回参加にタグ付きの auth key を使います。

Muse が書く説明は自由文であり、その真偽を purrmit は検証できません。認可画面では説明と実行内容（対象・cwd・実際に実行されるコマンド全文）を分けて表示し、ユーザーがコマンドそのものを確認できるようにします。

## 用語

| 用語 | 意味 |
| --- | --- |
| Muse | Tailscale 上のクラウドエージェント。SSH クライアントとしてゲートウェイへ接続する |
| ゲートウェイ | purrmit が動くローカルマシン。Muse から見える唯一の SSH 入口 |
| tsnet | Tailscale のノード機能をプロセス内に組み込むための Go パッケージ（`tailscale.com/tsnet`） |
| auth key | ゲートウェイを tailnet に初回参加させるためのタグ付き鍵（`tskey-auth-...`） |
| ターゲット | コマンドの実行先。ゲートウェイ自身（`local`）か、ゲートウェイから SSH で届くホスト |
| リクエスト | Muse が 1 回の exec で送る「説明 + ターゲット + コマンド」のまとまり |
| 認可コンソール | ユーザーがリクエストを確認し、認可または拒否するローカル端末の UI |
| 認可 | 1 件のリクエストに対して 1 回だけ行う許可。拒否・質問・時間切れ・切断は実行しない |
| 質問 | 認可コンソールから Muse へ返す確認や指示。元のリクエストは実行せずに終了し、Muse は新しいリクエストを出し直す |

## 全体構成

```text
[Muse（tailnet、tag:muse-agent）]
    │ SSH over Tailscale（公開鍵認証、exec "request" + stdin の JSON）
    ▼
[ゲートウェイ: purrmit serve]（systemd user unit）
    ├─ tsnet（プロセス内蔵の Tailscale ノード）
    │    ・ts_authkey（0600 ファイル）で tailnet に参加、状態は state_dir/tsnet
    │    ・tailnet の仮想ポート（既定 443）で待ち受け。ホストのポートは開けない
    │    ・LocalClient().WhoIs で接続元タグを allowed_tags と照合
    ├─ SSH サーバー
    │    ・公開鍵認証、シェル・PTY・サブシステム・転送は拒否
    │    ・接続ごとに 1 リクエスト
    ├─ 承認キュー・監査ログ（state_dir 0700、ファイル 0600）
    │    ▲ Unix socket 0600（$XDG_RUNTIME_DIR/purrmit/console.sock）
    │    │
    │  [purrmit console]（ローカル端末の TUI、任意で通知コマンド）
    └─ executor
          ├─ local: /bin/sh -c <command>（ゲートウェイ上、実行ユーザー権限）
          └─ ssh:   ssh -T ... <destination> <remote command>
                         │ ホストの通常のネットワーク、~/.ssh/config、ssh-agent、known_hosts
                         ▼
                   [対象ホスト（本番など）]
```

ゲートウェイはユーザーのローカルマシンに置き、本番サーバーには purrmit を配備しません。tsnet は Muse からゲートウェイへの入口にだけ使い、認可後の SSH 実行はゲートウェイのユーザーが普段使っている `ssh` の設定と認証をそのまま使います。コマンドはサンドボックスで隔離せず、ローカルならゲートウェイのユーザー権限、SSH 先ならその接続ユーザーの権限で動きます。境界は認可です。

## Tailscale 接続（tsnet 内蔵）

`purrmit serve` は `tailscale.com/tsnet` でプロセス内に Tailscale ノードを作ります。ホストの tailscaled、TUN デバイス、root 権限、ホスト側の待ち受けポートは使いません。ホストの通常のネットワークから Tailscale の制御サーバーと DERP へ出られる必要があります。

設定 `tailscale` は次の項目を持ちます。

- **`hostname`**: tailnet 上のノード名。既定は `purrmit`。Muse からは `<hostname>.<tailnet>.ts.net` として解決される。
- **`auth_key_file`**: タグ付き auth key（`tskey-auth-...`）を 1 行書いたファイル。既定は `~/.config/purrmit/tailscale-authkey`。所有者がユーザーで、パーミッションが 0600 または 0400 でなければ起動を拒否する。読み込んだ鍵はメモリだけに置き、引数・環境変数・設定 JSON・ログ・監査ログには出さない。
- **`state_dir`**: tsnet のノード状態の保存先。既定は `~/.local/state/purrmit/tsnet`（0700）。ノードの秘密鍵を含むため 0700 を維持し、バックアップから漏えいに注意する。
- **`tags`**: ノードに広告するタグ（例: `["tag:muse-use"]`）。auth key に付けたタグと、tailnet の `tagOwners` の権限に従う。ACL で Muse からこのタグのノードへ `listen_port` だけを許可する。
- **`allowed_tags`**: 接続を許可する接続元ノードのタグのリスト。必須で 1 件以上（例: `["tag:muse-agent"]`）。
- **`listen_port`**: tailnet 上で待ち受けるポート（1〜65535、既定 443）。tsnet のユーザー空間リスナーの仮想ポートなので、ホストの特権ポートや競合の心配はない。ACL の宛先ポートと一致させる。

初回起動では `auth_key_file` を読み、`tsnet.Server` の `Hostname`、`AuthKey`、`Dir`、`AdvertiseTags` に設定して tailnet へ参加し、接続完了を待ってから待ち受けを始める。参加に失敗した場合は起動を失敗させ、systemd の再起動に任せる。

参加に成功するとノード状態が `state_dir` に保存され、次回以降は auth key なしで参加できる（tsnet は状態があれば `AuthKey` を無視する）。`state_dir` にノード状態が無いのに `auth_key_file` も無い場合は、対話的な認証 URL に頼らず起動を失敗させる。初回参加後に auth key ファイルを削除してよいのはこのためで、削除はユーザーが行う。

接続を受け付けたら、`tsnet.Server.LocalClient()` の `WhoIs` に接続元アドレスを渡してノード情報を引く。取得したノードのタグに `allowed_tags` のいずれかが含まれていなければ接続を閉じる。タグの無いユーザー所有ノードは v1 では受け付けない。

## 処理の流れ

1. Muse が tailnet 経由で `<hostname>.<tailnet>.ts.net:<listen_port>` へ接続する。tsnet が接続を受け付け、WhoIs で接続元ノードのタグが `allowed_tags` に含まれることを確認する。
2. Muse は SSH 公開鍵認証を受け、`authorized_keys_file` に登録された鍵で認証する。ユーザー名は設定の `ssh_user` と一致しなければならない。
3. Muse がセッションを開き、exec のコマンド文字列として `request` を送り、標準入力へ JSON リクエストを 1 件書いて EOF する。標準入力は最大 64 KiB まで読む。
4. `purrmit serve` はリクエストを検証する。必須項目、説明の非空、既知のターゲット、cwd が絶対パス、timeout の範囲、NUL 文字の不在、JSON の厳密さを見る。不正なら `error` イベントを返し、キューに入れない。
5. 検証を通ったら 128 bit の乱数からリクエスト ID を作り、不変のスナップショットとして保存して承認キューへ入れ、`pending` イベントを返す。通知コマンドが設定されていれば実行する。
6. 認可コンソールがリクエストを表示する。ユーザーが認可・拒否・質問のいずれかを選ぶ。`approval_timeout_sec`（既定 600 秒）以内に応答がなければ自動拒否する。Muse が判断前に切断した場合も取り消す。
7. 認可された場合だけ、保存済みスナップショットをそのまま executor へ渡して実行を開始し、`approved` イベントを送る。標準出力と標準エラーを `stdout` / `stderr` イベントで流し、終了時に `exit` イベントを返す。
8. 拒否なら `denied`、質問なら `question` と質問文、時間切れなら `timeout` を返して終了する。コマンドは実行しない。質問を受けた Muse は、回答や修正した説明を添えて新しいリクエストを送り直す。元のリクエストは終了しており、あとから認可することはできない。
9. リクエスト、判断、実行結果を監査ログへ追記する。

実行開始後に Muse との接続が切れても、コマンドはそのまま完走させ、出力だけ破棄する。認可済みのコマンドを途中で殺すと、本番環境で中途半端な状態が残るおそれがあるためです。判断前に切断されたリクエストは実行しない。

## SSH 入口

SSH サーバーは `golang.org/x/crypto/ssh` で実装し、tsnet のリスナー（`tsnet.Server.Listen("tcp", ":<listen_port>")`）の上で待ち受けます。

- **待ち受け**: tsnet の tailnet 仮想ポートだけを待ち受け、ホストのインターフェースやポートは開かない。接続は tailnet 内のピアからだけ届く。どのピアが到达できるかは Tailscale ACL で、`Muse のタグ → ゲートウェイのタグ:listen_port` だけを許可する。
- **接続元の検証**: TCP 接続を受け付けた直後に WhoIs でノード情報を引き、タグが `allowed_tags` に含まれなければ閉じる。WhoIs に失敗した接続も閉じる。認可画面と監査ログにはノード名とタグを残す。
- **認証**: SSH は公開鍵認証のみ。`authorized_keys_file` に OpenSSH 形式で書かれた鍵だけを受け付ける。パスワード認証と keyboard-interactive は無効にする。認証に失敗した接続は切断する。
- **ユーザー名**: 設定 `ssh_user`（既定 `purrmit`）と一致する接続だけを受け付ける。OS のユーザーアカウントとは対応させない。
- **ホスト鍵**: 初回起動時に Ed25519 のホスト鍵を `state_dir/host_ed25519_key`（0600）へ生成し、指紋をログに出す。Muse 側は known_hosts に固定する。
- **許可するリクエスト**: セッションチャネルの exec で、コマンド文字列が完全に `request` と一致するものだけ。シェル（`shell`）、PTY（`pty-req`）、サブシステム（`subsystem`）、X11 転送、ポート転送、agent 転送は拒否する。環境変数の要求も受け付けない。
- **接続の扱い**: 1 接続につき 1 セッション・1 リクエストまで。応答を終えたら接続を閉じる。認証の待ち時間は 10 秒、認証後にリクエストを受け取るまでの制限時間は 30 秒、同時接続数は `max_connections`（既定 16）まで。

## リクエストと応答

### 標準入力の JSON リクエスト

exec の `request` に対して、標準入力から次の形の JSON を 1 件読む。未知のフィールド、必須フィールドの欠落、複数の JSON 値、64 KiB を超える入力は拒否する。

```json
{
  "explanation": "デプロイ後のアプリの稼働状態と直近のログを確認します",
  "target": "prod",
  "cwd": "/srv/app",
  "command": "systemctl is-active app && tail -n 20 /var/log/app.log",
  "timeout_sec": 120
}
```

| フィールド | 必須 | 仕様 |
| --- | --- | --- |
| `explanation` | 必須 | UTF-8 の説明文。1〜4096 バイト。空白だけの値と NUL 文字は拒否する。改行は使える |
| `target` | 必須 | 設定 `targets` に登録されたターゲット名 |
| `command` | 必須 | 実行するシェルコマンド文字列。1〜32768 バイト。NUL 文字は拒否する。改行とシェル演算子はそのまま使える |
| `cwd` | 任意 | 実行時の作業ディレクトリ。`/` で始まる絶対パス。4096 バイトまで。制御文字と NUL 文字は拒否する。省略時はターゲットの既定 cwd（local はホームディレクトリ、ssh はリモートのホームディレクトリ） |
| `timeout_sec` | 任意 | 認可後の実行時間の上限（秒）。1〜`max_exec_timeout_sec`（既定 3600）。省略時は `default_exec_timeout_sec`（既定 300） |

`command` は 1 つのまとまりとして認可する。`a && b` や `a; b` のような複合コマンドも、表示された文字列全体が 1 回の認可で実行される。認可画面はこれを省略せず表示する。

`target` は設定に書かれた名前だけを受け付ける。Muse が任意のホスト名や SSH オプションを指定することはできない。

### 標準出力の NDJSON イベント

応答は 1 行 1 イベントの JSON とする。1 イベントは 1 MiB 以内に収める。

| `event` | 追加フィールド | 意味 |
| --- | --- | --- |
| `pending` | `id`, `expires_at` | 承認キューに入った。`id` は 128 bit 乱数の 16 進 32 文字、`expires_at` は UTC の RFC 3339 |
| `approved` | `id` | ユーザーが認可した。直後に実行を始める |
| `denied` | `id`, `reason` | ユーザーが拒否した。`reason` はユーザーが入力した場合だけ付く |
| `question` | `id`, `question` | ユーザーがエージェントへ質問を返した。コマンドは実行せず、リクエストを終了する。Muse は新しいリクエストで回答や修正を送る |
| `timeout` | `id`, `phase` | `phase` は `"approval"`。認可待ちの時間切れで、実行していない |
| `stdout` | `data` | 標準出力のチャンク。`data` は base64。1 チャンクの実データは最大 32 KiB |
| `stderr` | `data` | 標準エラーのチャンク。形式は `stdout` と同じ |
| `exit` | `code`, `timed_out` | 認可後に実行が終わった。`code` は 0〜255（シグナル終了は 128 + シグナル番号）、`timed_out` は実行時間切れで purrmit が止めた場合に `true` |
| `error` | `code`, `message` | キューに入る前の検証失敗、または内部エラー。`code` は `invalid_request` / `unknown_target` / `busy` / `internal` |

SSH の exit-status は、実行した場合はその終了コード（0〜255）、実行しなかった場合は 1 を返す。エージェントは NDJSON のイベント種別を正として扱う。

## 認可コンソール

`purrmit console` はローカル端末で動く TUI で、`$XDG_RUNTIME_DIR/purrmit/console.sock`（ソケット 0600、ディレクトリ 0700）へ接続する。同じ OS ユーザーのプロセスだけが接続できる。v1 では認可の判断をネットワークから受け付ける経路を持たない。

### 表示内容

認可画面には次の項目を表示する。

- 依頼元: Tailscale のノード名とタグ、接続元 IP アドレス、使用された公開鍵のコメントと SHA-256 指紋
- リクエスト ID、受信時刻、残り時間、待ち件数
- ターゲット名と解決後の実行先（`local` ならゲートウェイ上、ssh なら `destination` とポート）
- cwd
- 説明（Muse が書いた自由文であることを明示する）
- 実際に実行されるコマンド全文（local は `/bin/sh -c` に渡す文字列、ssh はリモートで実行される文字列。cwd を含めた組み立て後の全文）

説明とコマンドは視覚的に分ける。制御文字、ESC、CR、双方向制御文字は端末へそのまま出さず、可視のエスケープ表記にする。改行は行番号付きで表示し、長いコマンドはスクロールできるようにする。黙って切り詰めない。実行内容の判断はコマンド全文で行えるようにし、説明は判断の補助として扱う。

### 操作とタイムアウト

| キー | 動作 |
| --- | --- |
| `y` | 表示中のリクエストを 1 回だけ認可する |
| `n` | 拒否する |
| `r` | 理由を 1 行入力して拒否する。入力した理由は `denied` イベントと監査ログに載る |
| `q` | 質問を 1 行入力してエージェントへ返す。コマンドは実行せず、リクエストを終了する |
| `Esc` / `Ctrl-C` | コンソールを閉じる。待ちリクエストはデーモンに残り、時間切れで自動拒否される |
| `?` | キー操作の説明を表示する |

- 判断は表示中のリクエストに対する 1 回だけの操作で、送るのは `{id, decision, text}` のみ。`decision` は `allow` / `deny` / `question`、`text` は拒否理由または質問文とする。`question` の `text` は空白のみを拒否し 4096 バイトまで、`allow` の `text` は空にする。デーモンはリクエスト ID から保存済みスナップショットを引き、そこに書かれたコマンドだけを実行する。コンソールからコマンドを差し替えることはできない。
- `question` は元のリクエストを実行せずに終了する。同じリクエスト ID をあとから認可することはできない。質問を受け取った Muse は、回答や修正した説明、必要なら修正したコマンドを添えて、新しいリクエストを出し直す。新しいリクエストにも改めて説明と認可が必要になる。
- ソケット上の通信は NDJSON とする。デーモンからコンソールへは、表示に必要な全フィールドを持つ `pending` と、他のコンソールでの判断や期限切れを知らせる `resolved` を送る。コンソールからデーモンへは `decision` を送る。接続時に未決の `pending` をまとめて送る。
- 複数のコンソールを同時に接続できるが、同じリクエストへの判断は最初の 1 回だけ有効で、期限切れや処理済みの ID への判断は無視する。
- 通知コマンド（`notify_command`）は新しい待ちリクエストが届くたびに引数配列のまま直接実行する（シェルを介さない）。実行時間は 5 秒で打ち切り、失敗しても認可処理は続ける。通知にはコマンドや説明を含めない。
- 待ちリクエストが複数あるときは古い順に表示し、残り時間を過ぎたものは自動拒否してキューから除く。

## 実行

### ターゲット設定

`targets` のキーがターゲット名になる。名前は `[A-Za-z0-9][A-Za-z0-9_-]*` とする。

- `type: "local"`: ゲートウェイ上で実行する。任意で既定の `cwd` を指定できる（省略時はユーザーのホームディレクトリ）。
- `type: "ssh"`: ゲートウェイから SSH で実行する。`destination` は OpenSSH の `user@host` または `~/.ssh/config` のホスト別名。先頭が `-` の値、空白・制御文字・NUL を含む値は拒否する。任意で `port`（1〜65535）と既定の `cwd` を指定できる。

SSH ターゲットへの接続はホストの通常のネットワークスタックとシステムの `ssh` を使い、tsnet のトンネルは使いません。tailnet 経由でしか届かないホストは v1 の対象外で、必要になったら `tsnet.Dial` を使う executor を追加します。

### local の実行

- `exec.Command("/bin/sh", "-c", command)` を直接起動する。コマンド文字列は認可画面で表示したものをそのまま使う。
- `Dir` に cwd（リクエスト値、なければターゲット既定値）を設定する。作業ディレクトリが存在しない場合は実行せず、`exit` ではなく `error`（`internal`）を返す。
- 標準入力は `/dev/null`。標準出力と標準エラーをパイプから読み、base64 の `stdout` / `stderr` イベントで流す。実行を開始できない場合（作業ディレクトリが消えた場合など）は `error`（`internal`）を返す。
- 環境変数はデーモンの環境を引き継ぐ。systemd user unit には必要な `PATH` と、SSH を使う場合の `SSH_AUTH_SOCK` を設定する。
- 独自のプロセスグループで起動し、実行時間切れではグループ全体に SIGTERM を送り、5 秒後に残っていれば SIGKILL する。`exit` の `code` は実際の終了結果、`timed_out` は `true` になる。
- PTY は使わない。入力を求めたり端末を要求したりするコマンドは失敗するか時間切れになる。

### ssh の実行

- ローカルシェルを介さず、`ssh` を引数配列で直接起動する。主な引数は `-T`、`-o BatchMode=yes`、`-o ForwardAgent=no`、`-o ForwardX11=no`、`-o ClearAllForwardings=yes`、`-o ConnectTimeout=10`、必要なら `-p <port>`、`destination`、リモートコマンド文字列。
- `BatchMode=yes` によりパスワードやパスフレーズの対話をさせず、失敗させる。ホスト鍵の確認はユーザーの known_hosts と `~/.ssh/config` に従う。ssh-agent は認証に使うが、リモートへ転送しない。
- SSH で送るリモートコマンド文字列は次のように組み立てる。cwd が無ければ `command` そのもの。cwd があれば `cd -- <シェル用に単一引用符でエスケープした cwd> && <command>`。認可画面にはこの組み立て後の文字列全文を表示する。
- 標準入力は `/dev/null`。標準出力と標準エラーは ssh プロセスのものを `stdout` / `stderr` イベントで流す。SSH 自体のエラーメッセージも stderr に混ざる。
- 実行時間切れではローカルの ssh プロセスグループを終了し、`timed_out: true` とする。接続が切れるとリモート側のコマンドも通常は終了するが、確実な停止はリモート側の設定に依存する。長時間動く本番コマンドではターゲット側でもタイムアウトを付けることを推奨する。
- リモートコマンドの終了コードは ssh の終了コード経由で `exit.code` になる。ssh 自体が接続失敗した場合も `exit` イベント（終了コード 255 など）になる。

## 設定ファイルとパス

設定ファイルは `~/.config/purrmit/config.json` を読み、`-config` でパスを変更できます。`~/` で始まるパスはホームディレクトリに展開します。JSON は `encoding/json` の `DisallowUnknownFields` で読み、未知のフィールドを拒否します。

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

| フィールド | 既定値 | 内容 |
| --- | --- | --- |
| `tailscale.hostname` | `"purrmit"` | tailnet 上のノード名。`<hostname>.<tailnet>.ts.net` になる |
| `tailscale.auth_key_file` | `~/.config/purrmit/tailscale-authkey` | タグ付き auth key を 1 行書いた 0600 のファイル。初回参加に必要。状態があれば省略・削除可 |
| `tailscale.state_dir` | `~/.local/state/purrmit/tsnet` | tsnet のノード状態。0700 |
| `tailscale.tags` | `[]` | ノードに広告するタグ。ACL の `tagOwners` と auth key の権限に従う |
| `tailscale.allowed_tags` | なし（必須） | 接続を許可する接続元タグ。1 件以上 |
| `tailscale.listen_port` | `443` | tailnet 上で待ち受ける仮想ポート（1〜65535）。ACL の宛先ポートと一致させる |
| `ssh_user` | `"purrmit"` | SSH 接続で受け付けるユーザー名 |
| `authorized_keys_file` | `~/.config/purrmit/authorized_keys` | Muse の公開鍵を OpenSSH 形式で並べたファイル |
| `state_dir` | `~/.local/state/purrmit` | ホスト鍵と監査ログの置き場。0700 で作る |
| `approval_timeout_sec` | `600` | 認可待ちの上限。60〜3600 |
| `default_exec_timeout_sec` | `300` | リクエストが `timeout_sec` を省略したときの実行上限 |
| `max_exec_timeout_sec` | `3600` | リクエストで指定できる実行上限の最大値 |
| `max_connections` | `16` | 同時に受け付ける SSH 接続数 |
| `max_pending` | `32` | 承認待ちにできるリクエスト数。超えた新規接続は `busy` を返す |
| `notify_command` | なし | 待ちリクエストが増えたときに実行する引数配列。シェルを介さない。任意 |
| `targets` | なし（必須） | 実行先の定義。最低 1 件 |

ランタイムのソケットは `$XDG_RUNTIME_DIR/purrmit/console.sock`（ディレクトリ 0700、ソケット 0600）に置きます。`$XDG_RUNTIME_DIR` が無い環境では起動を失敗させます。

## セキュリティと脅威モデル

### 前提

- Tailscale の制御サーバー、ノード認証、ACL を信頼する。ゲートウェイはタグ付き auth key で参加し、Muse のノードは `tag:muse-agent` を持つ。ACL で `tag:muse-agent → ゲートウェイのタグ:listen_port` だけを許可する。
- `auth_key_file` は 0600 のローカルファイルで管理し、ログや引数に出さない。初回参加後に削除してよい。ノード状態（`tailscale.state_dir`）はノード鍵を含む秘密として扱う。
- ゲートウェイの OS ユーザーとローカル環境（端末、ssh-agent、SSH 鍵）は信頼する。同じユーザーで動く別プロセスと root は防御の対象外とする（同じユーザーは自分でコマンドを実行できる）。
- ユーザーは認可画面でコマンド全文とターゲットを確認する。説明は Muse が書いた未信頼のテキストとして扱い、真偽は保証しない。
- Muse の SSH 鍵が漏れても、認可を経ずにコマンドは実行できない。ただし待ちリクエストを並べることはできるため、鍵の失効は `authorized_keys_file` から削除して行う。auth key は参加専用で、コマンド認証には使わない。

### 攻撃と対策

| 攻撃・事故 | 対策 |
| --- | --- |
| 説明を付けずに実行させる | `explanation` を必須にし、空・空白のみを拒否する。説明が無いリクエストはキューに入れない |
| 認可を回避して実行させる | 認可は 1 リクエスト 1 回の明示操作のみ。既定拒否で、コンソールが無い・応答が無い・切断した場合は実行しない。質問は許可として扱わない。恒久許可や自動許可を持たない |
| 説明が不十分・不明瞭 | `q` で質問を返し、元のリクエストを実行せずに終了できる。Muse は回答や修正した説明を添えて新しいリクエストを出し直す |
| 認可後にコマンドをすり替える | デーモンは検証済みリクエストを不変スナップショットとして保持し、認可後はそれを実行する。判断は ID だけを受け取り、コンソールから実行内容を送らせない（TOCTOU 対策） |
| SSH 経由でシェルやトンネルを開く | シェル、PTY、サブシステム、X11・ポート・agent 転送を拒否する。exec `request` の 1 リクエストだけを受け付け、接続ごとに 1 回で閉じる |
| 認可画面の偽装・制御文字による隠蔽 | 制御文字、ESC、CR、双方向制御文字を可視表記にする。説明とコマンドを分離し、コマンド全文を省略せず表示する。改行を含むコマンドは行番号を付ける |
| JSON やシェルの解釈ずれで別のコマンドが動く | リクエストは厳密な JSON 1 件のみ。未知フィールド、NUL、複数値、上限超過を拒否する。ssh と通知コマンドはシェルを介さず引数配列で起動し、cwd は単一引用符でエスケープする。ターゲットは設定済みの名前だけを使う |
| リプレイ・二重実行 | 接続ごとに 1 リクエスト。リクエスト ID は毎回乱数で作り、判断は待ち状態の ID に 1 回だけ適用する。同じリクエストの結果をキャッシュして再利用しない |
| 切断との競合 | 切断と判断は同じロックで処理し、判断前に切断されたら取り消す。実行開始後の切断ではコマンドを続行し、出力は捨てる |
| 外部ネットワークからの到達 | ホストのポートは開かず、tsnet の tailnet リスナーだけで待ち受ける。ACL で接続元タグとポートを絞り、受け入れ時に WhoIs で `allowed_tags` を再確認する。タグの無いノードや不一致のノードは閉じる |
| Tailscale ノードのなりすまし・誤接続 | ノード認証は Tailscale のノード鍵と制御サーバーに委ねる。アプリ側は WhoIs のノード情報で許可タグを確認し、SSH 公開鍵認証も必須にする。auth key ファイルは 0600、状態ディレクトリは 0700 |
| auth key の漏えい | auth key は 0600 のファイルから読み、メモリ以外に置かない。ログ・引数・設定 JSON に出さない。初回参加後にファイルを削除でき、漏えい時は Tailscale 管理画面で鍵とノードを失効させる |
| 大量の接続・出力による資源消費 | 接続数、待ち件数、リクエストサイズ、コマンド長、実行時間に上限を設ける。出力は上限付きチャンクで逐次流し、監査ログには保存しない。時間切れでプロセスグループを止める |
| 秘密情報の漏えい | 認証情報を設定 JSON に書かない。SSH はユーザーの ssh-agent と ssh config に任せる。監査ログとホスト鍵は 0600、状態ディレクトリは 0700。通知と systemd journal にはコマンドや説明を出さない |
| 説明の虚偽 | 技術的な検証はしない。認可画面で説明を未信頼として明示し、実際のコマンド・ターゲット・cwd を判断の中心に置く。監査ログに説明とコマンドを残す |

### v1 の対象外

- コマンドのサンドボックス化や隔離。実行ユーザーの OS 権限で動く。
- 対話的な PTY セッション、標準入力の転送、SCP/SFTP、ポート転送、agent 転送。
- スマートフォンからの認可。v1 はローカル端末だけ。
- 複数ユーザー、権限管理、承認ルールの自動化。
- 本番サーバーへの purrmit 常駐（各ホストの agent モード）と、tailnet 経由でしか届かない SSH ターゲット。
- 説明文の自動生成や真偽の検証。説明は依頼側のエージェントが書く。
- ホストの Tailscale や tailscaled の利用。purrmit は自前の tsnet ノードだけを使う。

## 監査ログ

`state_dir/audit.jsonl`（0600）へ 1 行 1 JSON で追記します。記録する項目は次のとおりです。

- `request`: 受信時刻、リクエスト ID、Tailscale のノード名とタグ、接続元 IP、公開鍵の指紋とコメント、ターゲット、cwd、コマンド、説明、実行タイムアウト、正規化したリクエストの SHA-256
- `decision`: 判断時刻、ID、認可 / 拒否 / 質問 / 時間切れ / 切断による取り消し、拒否理由または質問文
- `execution`: 開始時刻、終了時刻、終了コード、実行時間切れの有無、起動に失敗した場合のエラー

コマンドには秘密情報が含まれる場合があるため、ログは 0600 のローカルファイルだけに置き、通知や journal には出さない。出力本文は記録しない。ローテーションは 10 MiB で 5 世代を予定する。

## 将来の拡張

### スマートフォン認可（WebAuthn / パスキー）

v1 はローカル端末のコンソールだけで認可する。将来、Tailscale 経由の HTTPS 承認ページを追加するときは、WebAuthn（パスキー）を既存規格として使う。

- 承認ページは tsnet の TLS リスナー（Tailscale が発行する証明書）で HTTPS にし、ワンタイム URL を開いたスマートフォンでパスキー認証する。
- WebAuthn のチャレンジには、リクエスト ID と正規化したリクエストの SHA-256 を紐付ける。ユーザー確認（UV）を必須にし、認可されたリクエストの内容が変わっていないことを保証する。
- 認可は引き続き 1 回ごとで、恒久許可は作らない。承認エンドポイントは v1 では実装せず、開けない。

### 各ホスト常駐（agent モード）

ゲートウェイから SSH で届かないホストに purrmit を常駐させ、OpenSSH の `authorized_keys` の強制コマンドとして起動する形態は将来の候補とする。承認要求をユーザーの承認ハブへ届ける経路と、ホストごとの配備・ACL が必要になる。

### tailnet 経由の SSH ターゲット

v1 の SSH 実行はホストの通常のネットワークを使う。tailnet 経由でしか届かないホストを対象にする場合は、tsnet の `Dial` で接続する executor を追加する。

## 実装計画

Go 1.27 以降、`CGO_ENABLED=0` の静的単一バイナリとして実装する。モジュールパスは `github.com/nananek/purrmit` を予定する。

### 依存

- 標準ライブラリ（`encoding/json`、`net`、`os/exec`、`crypto/ed25519`、`crypto/sha256` など）
- `tailscale.com/tsnet` — プロセス内蔵の Tailscale ノードと WhoIs
- `golang.org/x/crypto/ssh` — SSH サーバー
- `golang.org/x/term` — 認可コンソールの端末制御

バージョンは `go.mod` と `go.sum` で固定する。tsnet は依存パッケージが多くバイナリサイズも増えるが、ホストの tailscaled や外部バイナリ、VM を用意せず単一バイナリで完結することを優先する。TUI フレームワークや YAML パーサーは入れない。

### パッケージ構成（予定）

```text
cmd/purrmit/          CLI の入口（serve / console / version）
internal/config/      設定ファイルの読み込みと検証
internal/tailnet/     tsnet の起動、auth key ファイルの読み込み、WhoIs によるピア検証
internal/protocol/    リクエスト検証、イベント定義、正規化ダイジェスト
internal/sshserver/   SSH サーバー、公開鍵認証、exec の制限
internal/approval/    承認キューの状態機械（待ち・認可・拒否・時間切れ・切断）
internal/console/     ローカル TUI、制御文字の無害化、通知
internal/executor/    local と ssh の実行、cwd のエスケープ、タイムアウト
internal/audit/       監査ログの追記
```

### 最初に書くファイルとテスト

1. `go.mod` と `internal/protocol` — リクエスト検証（未知フィールド、説明の空、NUL、各上限）とイベントのエンコード・デコードを表駆動テストで固定する。
2. `internal/config` — 厳密な JSON 読み込み、`tailscale` 設定の検証（`allowed_tags` が非空、`listen_port` の範囲、`auth_key_file` の権限 0600/0400、状態が無く鍵も無いときの起動拒否）、未知のターゲットの拒否をテストする。
3. `internal/tailnet` — auth key ファイルの読み込みと権限検査、状態があるときの鍵省略、WhoIs 結果のタグ照合を、tsnet を起動しない偽のピア検証でテストする。
4. `internal/approval` — 偽の時計を使い、認可・拒否・質問・時間切れ・切断の競合、判断の単回性、期限切れ ID の無視、質問で終了した ID をあとから認可できないことをテストする。
5. `internal/executor` — local の cwd とタイムアウト（プロセスグループの終了）、ssh の引数組み立てと cwd の引用符エスケープをテストする。実際の本番ホストには接続しない。ssh は偽の実行ファイルに差し替えて引数と終了コードを確かめる。
6. `internal/console` — 制御文字・ESC・双方向制御文字を含む説明とコマンドが、端末へ生の制御列として出ないことと、質問文の空・長さ超過の入力を拒否することをテストする。
7. `internal/sshserver` — ループバックの一時ポートで in-process の SSH クライアントを使い、公開鍵認証、シェル・PTY の拒否、1 接続 1 リクエスト、認可後の stdout ストリーム、拒否・質問時に実行されないこと、`question` イベントが質問文を返すことを結合テストする。リスナーとピア検証はインターフェースで差し替える。

手動確認は、local ターゲットで `echo` の認可・拒否・時間切れ・切断を確認し、その後に実際の tailnet でタグ付き auth key を使って参加・WhoIs のタグ照合・Muse からの SSH 依頼を確認する。systemd user unit と通知コマンドは結合テストの対象外とし、手動で確認する。

### ビルドと配布（予定）

```sh
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/purrmit ./cmd/purrmit
```

`purrmit serve` は systemd user unit（`Restart=on-failure`）で常駐させ、ログインしていない間も動かす場合は `loginctl enable-linger` を使う。コンテナ化しない理由は [decisions.md](decisions.md) に記録しています。
