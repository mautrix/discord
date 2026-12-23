module go.mau.fi/mautrix-discord

go 1.27.0

toolchain go1.27.5

require (
	github.com/bwmarrin/discordgo v0.27.0
	github.com/coder/websocket v1.8.17
	github.com/google/uuid v1.6.0
	github.com/imroc/req/v3 v3.57.0
	github.com/refraction-networking/utls v1.8.3-0.20261118233537-360383f893fb
	github.com/rs/zerolog v1.35.1
	github.com/yuin/goldmark v1.8.8
	go.mau.fi/util v0.12.1-0.20261216160501-f1666fa6a536
	golang.org/x/net v0.65.0
	golang.org/x/term v0.49.0
	gopkg.in/yaml.v3 v3.0.1
	maunium.net/go/mautrix v0.34.1-0.20261223143515-2c867a290cd2
)

require (
	filippo.io/edwards25519 v1.2.0 // indirect
	github.com/andybalholm/brotli v1.2.4 // indirect
	github.com/coreos/go-systemd/v22 v22.7.0 // indirect
	github.com/google/go-querystring v1.2.0 // indirect
	github.com/icholy/digest v1.2.0 // indirect
	github.com/klauspost/compress v1.20.1 // indirect
	github.com/kr/text v0.2.0 // indirect
	github.com/lib/pq v1.12.3 // indirect
	github.com/mattn/go-colorable v0.1.14 // indirect
	github.com/mattn/go-isatty v0.0.21 // indirect
	github.com/mattn/go-sqlite3 v1.14.55 // indirect
	github.com/molecule-man/go-brrr v1.2.0 // indirect
	github.com/petermattis/goid v0.0.0-20261216001037-62aa10022a66 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	github.com/quic-go/quic-go v0.61.0 // indirect
	github.com/rs/xid v1.6.0 // indirect
	github.com/skip2/go-qrcode v0.0.0-20200617195104-da1b6568686e // indirect
	github.com/tidwall/gjson v1.21.3 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.3.1 // indirect
	github.com/tidwall/sjson v1.2.12 // indirect
	go.mau.fi/zeroconfig v0.2.0 // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/exp v0.0.0-20261214193729-c46b427933ef // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	gopkg.in/natefinch/lumberjack.v2 v2.2.1 // indirect
	maunium.net/go/mauflag v1.0.0 // indirect
)

replace github.com/bwmarrin/discordgo => github.com/beeper/discordgo v0.0.0-20261223003057-254c365ffed5

replace github.com/imroc/req/v3 => github.com/beeper/req/v3 v3.0.0-20260925135712-b49593750e56
