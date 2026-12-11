package torrent

import (
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"time"

	pp "github.com/james-lawrence/torrent/btprotocol"
	"github.com/james-lawrence/torrent/connections"
	"github.com/james-lawrence/torrent/dht"
	"github.com/james-lawrence/torrent/dht/int160"
	"github.com/james-lawrence/torrent/dht/krpc"
	"github.com/james-lawrence/torrent/internal/bytesx"
	"github.com/james-lawrence/torrent/internal/errorsx"
	"github.com/james-lawrence/torrent/internal/langx"
	"github.com/james-lawrence/torrent/internal/netx"
	"github.com/james-lawrence/torrent/internal/userx"
	"github.com/james-lawrence/torrent/storage"
	"github.com/james-lawrence/torrent/tracker"
	"golang.org/x/exp/constraints"
	"golang.org/x/time/rate"

	"github.com/james-lawrence/torrent/mse"
)

// DefaultHTTPUserAgent ...
const DefaultHTTPUserAgent = "Ghost-Torrent/1.0"

// ClientConfig not safe to modify this after it's given to a Client.
type ClientConfig struct {
	defaultCacheDirectory string
	defaultStorage        storage.ClientImpl
	defaultMetadata       MetadataStore
	dht                   *dht.Server
	extensionbits         pp.ExtensionBits // Our BitTorrent protocol extension bytes, sent in the BT handshakes.

	UpnpID string

	// Upload even after there's nothing in it for us.
	Seed bool `long:"seed"`

	// how long a torrent may go without activity before it is unloaded from memory.
	// zero disables idle unloading.
	idleTimeout time.Duration

	// how often connections send keepalives. a connection that has sent nothing for two intervals
	// is dropped.
	keepAliveTimeout time.Duration

	// how often a connection's writer wakes up when it has nothing to do once a torrent enters endgame,
	// shorter so requests that were fulfilled by other connections are cancelled promptly.
	endgameIdleTimeout time.Duration

	// Only applies to chunks uploaded to peers, to maintain responsiveness
	// communicating local Client state to peers. Each limiter token
	// represents one byte. The Limiter's burst must be large enough to fit a
	// whole chunk, which is usually 16 KiB (see TorrentSpec.ChunkSize).
	UploadRateLimiter limiter
	// Rate limits all reads from connections to peers. Each limiter token
	// represents one byte. The Limiter's burst must be bigger than the
	// largest Read performed on a the underlying rate-limiting io.Reader
	// minus one. This is likely to be the larger of the main read loop buffer
	// (~4096), and the requested chunk size (~16KiB, see
	// TorrentSpec.ChunkSize).
	DownloadRateLimiter limiter

	maximumOutstandingRequests int

	// Number of dialing routines to run.
	dialPoolSize uint16

	// maximum number of BEP19 webseeds used by a torrent, a torrent can list hundreds of mirrors.
	webseedLimit uint16

	// rate limit for accepting connections
	acceptRateLimiter limiter

	HeaderObfuscationPolicy HeaderObfuscationPolicy

	// The crypto methods to offer when initiating connections with header obfuscation.
	CryptoProvides mse.CryptoMethod
	// Chooses the crypto method to use when receiving connections with header obfuscation.
	CryptoSelector mse.CryptoSelector

	Error  logging // standard logging for errors, defaults to stderr
	Warn   logging // warn logging
	Logger logging // informational logging
	Debug  logging // debug logging, defaults to discard

	// HTTPProxy defines proxy for HTTP requests.
	// Format: func(*Request) (*url.URL, error),
	// or result of http.ProxyURL(HTTPProxy).
	// By default, it is composed from ClientConfig.ProxyURL,
	// if not set explicitly in ClientConfig struct
	HTTPProxy func(*http.Request) (*url.URL, error)
	// HTTPUserAgent changes default UserAgent for HTTP requests
	HTTPUserAgent string
	// Updated occasionally to when there's been some changes to client
	// behaviour in case other clients are assuming anything of us. See also
	// `bep20`.
	extendedHandshakeClientVersion string
	// Peer ID client identifier prefix. We'll update this occasionally to
	// reflect changes to client behaviour that other clients may depend on.
	// Also see `extendedHandshakeClientVersion`.
	bep20 string

	// Peer dial timeout to use when there are limited peers.
	NominalDialTimeout time.Duration
	// Minimum peer dial timeout to use (even if we have lots of peers).
	MinDialTimeout          time.Duration
	halfOpenConnsPerTorrent int

	// Maximum number of peer addresses in reserve.
	TorrentPeersHighWater int
	// Minumum number of peers before effort is made to obtain more peers.
	TorrentPeersLowWater int
	// Failed connection attempts after which a torrent discards a peer. see ClientConfigPeerMaxAttempts.
	PeerMaxAttempts uint64

	// Limit how long handshake can take. This is to reduce the lingering
	// impact of a few bad apples. 4s loses 1% of successful handshakes that
	// are obtained with 60s timeout, and 5% of unsuccessful handshakes.
	handshakesTimeout time.Duration

	dialer netx.Dialer

	// Don't add connections that have the same peer ID as an existing
	// connection for a given Torrent.
	dropDuplicatePeerIds bool

	Handshaker connections.Handshaker

	ConnectionClosed func(ih int160.T, stats ConnStats, remaining int)
	extensions       map[pp.ExtensionName]pp.Extension
}

func (cfg *ClientConfig) extension(id pp.ExtensionName) pp.ExtensionNumber {
	return cfg.extensions[id].ID
}

func (cfg *ClientConfig) Storage() storage.ClientImpl {
	return cfg.defaultStorage
}

func (cfg *ClientConfig) AnnounceRequest(s *Client) tracker.Announce {
	return tracker.Announce{
		UserAgent: cfg.HTTPUserAgent,
		ClientIp4: krpc.NewNodeAddrFromAddrPort(cfg.dht.DynamicAddrPort()),
		ClientIp6: krpc.NewNodeAddrFromAddrPort(cfg.dht.DynamicAddrPort()),
		Dialer:    cfg.dialer,
	}
}

func (cfg *ClientConfig) errors() logging {
	return cfg.Error
}

func (cfg *ClientConfig) warn() logging {
	return cfg.Warn
}

func (cfg *ClientConfig) info() logging {
	return cfg.Logger
}

func (cfg *ClientConfig) debug() logging {
	return cfg.Debug
}

// ClientConfigOption options for the client configuration
type ClientConfigOption func(*ClientConfig)

// useful for default noop configurations.
func ClientConfigNoop(c *ClientConfig) {}

func ClientConfigCompose(options ...ClientConfigOption) ClientConfigOption {
	return func(cc *ClientConfig) {
		for _, opt := range options {
			opt(cc)
		}
	}
}

func ClientConfigDialer(d netx.Dialer) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.dialer = d
	}
}

// ClientConfigInfoLogger set the info logger
func ClientConfigInfoLogger(l logging) ClientConfigOption {
	return func(c *ClientConfig) {
		c.Logger = l
	}
}

func ClientConfigDebugLogger(l logging) ClientConfigOption {
	return func(c *ClientConfig) {
		c.Debug = l
	}
}

// ClientConfigSeed enable/disable seeding
func ClientConfigSeed(b bool) ClientConfigOption {
	return func(c *ClientConfig) {
		c.Seed = b
	}
}

// ClientConfigIdleTimeout unload torrents from memory once they have had no activity for
// the given duration. a seeding torrent with connections is never idle. the torrent remains
// on disk and is reloaded when a peer connects. defaults to 5 minutes, zero disables idle unloading.
func ClientConfigIdleTimeout(d time.Duration) ClientConfigOption {
	return func(c *ClientConfig) {
		c.idleTimeout = d
	}
}

// ClientConfigKeepAlive how often connections send keepalives, a connection that has sent nothing
// for two intervals is considered dead and dropped. peers should be configured to match, a peer with a
// longer interval is dropped while quiet. defaults to 10 seconds.
func ClientConfigKeepAlive(d time.Duration) ClientConfigOption {
	return func(c *ClientConfig) {
		c.keepAliveTimeout = d
	}
}

// ClientConfigEndgameIdleTimeout how often a connection's writer wakes up when idle once a torrent enters
// endgame, where chunks are requested from multiple connections and the losers need to be cancelled promptly.
// defaults to 250 milliseconds.
func ClientConfigEndgameIdleTimeout(d time.Duration) ClientConfigOption {
	return func(c *ClientConfig) {
		c.endgameIdleTimeout = d
	}
}

func ClientConfigStorage(s storage.ClientImpl) ClientConfigOption {
	return func(c *ClientConfig) {
		c.defaultStorage = s
	}
}

func ClientConfigStorageDir(dir string) ClientConfigOption {
	return func(c *ClientConfig) {
		c.defaultStorage = storage.NewFile(dir)
		c.defaultMetadata = NewMetadataCache(dir)
	}
}

func ClientConfigHTTPUserAgent(s string) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.HTTPUserAgent = s
	}
}

func ClientConfigConnectionClosed(fn func(ih int160.T, stats ConnStats, remaining int)) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.ConnectionClosed = fn
	}
}

func ClientConfigEnableEncryption(cc *ClientConfig) {
	cc.HeaderObfuscationPolicy = HeaderObfuscationPolicy{
		Preferred: true,
		Required:  false,
	}
}

func ClientConfigFirewall(fw connections.FirewallStateful) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.Handshaker = connections.NewHandshaker(fw)
	}
}

func ClientConfigPEX(b bool) ClientConfigOption {
	return func(cc *ClientConfig) {
		if b {
			cc.extensions[pp.ExtensionNamePex] = pp.Extension{ID: pp.PEXExtendedID}
		} else {
			delete(cc.extensions, pp.ExtensionNamePex)
		}
	}
}

func ClientConfigMetadata(b bool) ClientConfigOption {
	return func(cc *ClientConfig) {
		if b {
			cc.extensions[pp.ExtensionNameMetadata] = pp.Extension{ID: pp.MetadataExtendedID, Private: true}
		} else {
			delete(cc.extensions, pp.ExtensionNameMetadata)
		}
	}
}

func ClientConfigExtension(name pp.ExtensionName) ClientConfigOption {
	return func(cc *ClientConfig) {
		var (
			maxid pp.ExtensionNumber = pp.ExtendedIdMax - 1
		)

		for _, ext := range cc.extensions {
			maxid = max(maxid, ext.ID)
		}

		cc.extensions[name] = pp.Extension{ID: maxid + 1}
	}
}

// change what extension bits are set.
func ClientConfigExtensionBits(bits ...uint) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.extensionbits = pp.NewExtensionBits(bits...)
	}
}
func ClientConfigMaxOutstandingRequests(n int) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.maximumOutstandingRequests = n
	}
}

// ClientConfigDHT specify the dht server the client uses to identify itself and discover peers.
// the dht is bound to sockets separately (see Gateway.Bind). nil is ignored, clients default to
// a socketless dht server.
func ClientConfigDHT(d *dht.Server) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.dht = d
	}
}

// OptionDefaultDHT gives the client a socketless dht server if it doesn't have one. use
// ClientConfigDHT to provide a server.
func OptionDefaultDHT(cc *ClientConfig) {
	if cc.dht == nil {
		cc.dht = errorsx.Must(dht.NewServer(32))
	}
}

func ClientConfigCacheDirectory(s string) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.defaultCacheDirectory = s
	}
}

// specify dialing timeouts healthy timeout for when the the torrent has sufficient peers connected.
// and starving when it lacks peers. defaults are 4 and 16 respectively. generally, when starving
// you'll want to be more forgiving and set a larger timeout.
func ClientConfigDialTimeouts(healthy, starving time.Duration) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.NominalDialTimeout = starving
		cc.MinDialTimeout = healthy
	}
}

// specify the number of routines for dialing peers
func ClientConfigDialPoolSize[T constraints.Integer](n T) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.dialPoolSize = max(uint16(n), 1)
	}
}

// specify the maximum number of webseeds a torrent uses, chosen at random from its url-list.
func ClientConfigWebseedLimit[T constraints.Integer](n T) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.webseedLimit = max(uint16(n), 1)
	}
}

// specify the low and high watermarks for torrent peering
func ClientConfigPeerLimits[T constraints.Integer](low, high T) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.TorrentPeersLowWater = int(low)
		cc.TorrentPeersHighWater = int(high)
	}
}

// specify the number of failed connection attempts after which a torrent discards a peer. a discarded peer
// is only used again if it is added again, see TunePeersPeriodic.
func ClientConfigPeerMaxAttempts[T constraints.Integer](n T) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.PeerMaxAttempts = uint64(max(n, 0))
	}
}

// specify the limit to the number of peers a torrent will attempt to connect to concurrently.
func ClientConfigMaxConnecting[T constraints.Integer](connecting T) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.halfOpenConnsPerTorrent = int(connecting)
		log.Println("returning setting Maximum number of half open", connecting)
	}
}

// specify the global capacity for uploading pieces to peers.
func ClientConfigUploadLimit(l limiter) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.UploadRateLimiter = l
	}
}

// specify the global capacity for downloading pieces from peers.
func ClientConfigDownloadLimit(l limiter) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.DownloadRateLimiter = l
	}
}

// specify the global capacity for accepting inbound connections
func ClientConfigAcceptLimit(l limiter) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.acceptRateLimiter = l
	}
}

// peer id prefix for BEP20 implementation.
func ClientConfigIDPrefix(prefix string) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.bep20 = prefix
	}
}

// how long we should wait for handshakes
func ClientConfigHandshakeTimeout(d time.Duration) ClientConfigOption {
	return func(cc *ClientConfig) {
		cc.handshakesTimeout = d
	}
}

// NewDefaultClientConfig default client configuration.
func NewDefaultClientConfig(mdstore MetadataStore, store storage.ClientImpl, options ...ClientConfigOption) *ClientConfig {
	return new(langx.Clone(ClientConfig{
		defaultCacheDirectory:          userx.DefaultCacheDirectory("torrents"),
		defaultMetadata:                mdstore,
		defaultStorage:                 store,
		extensionbits:                  defaultPeerExtensionBytes(),
		HTTPUserAgent:                  DefaultHTTPUserAgent,
		extendedHandshakeClientVersion: "ghost.torrent dev 2025",
		bep20:                          "-GT0002-",
		UpnpID:                         "ghost.torrent",
		maximumOutstandingRequests:     2048,
		NominalDialTimeout:             16 * time.Second,
		MinDialTimeout:                 4 * time.Second,
		halfOpenConnsPerTorrent:        64,
		TorrentPeersHighWater:          64,
		TorrentPeersLowWater:           16,
		PeerMaxAttempts:                math.MaxUint64, // peers are never discarded.
		handshakesTimeout:              4 * time.Second,
		keepAliveTimeout:               10 * time.Second,
		idleTimeout:                    5 * time.Minute,
		endgameIdleTimeout:             250 * time.Millisecond,
		UploadRateLimiter:              rate.NewLimiter(rate.Limit(128*bytesx.MiB), bytesx.MiB),
		DownloadRateLimiter:            rate.NewLimiter(rate.Limit(256*bytesx.MiB), bytesx.MiB),
		acceptRateLimiter:              rate.NewLimiter(rate.Limit(runtime.NumCPU()), runtime.NumCPU()),
		dialPoolSize:                   uint16(runtime.NumCPU()),
		webseedLimit:                   8,
		dialer:                         &net.Dialer{Timeout: 15 * time.Second},
		HeaderObfuscationPolicy: HeaderObfuscationPolicy{
			Preferred: false,
			Required:  false,
		},
		CryptoSelector:   mse.DefaultCryptoSelector,
		CryptoProvides:   mse.AllSupportedCrypto,
		Logger:           discard{},
		Warn:             discard{},
		Debug:            discard{},
		Error:            log.Default(),
		ConnectionClosed: func(t int160.T, stats ConnStats, remaining int) {},
		Handshaker: connections.NewHandshaker(
			connections.AutoFirewall(),
		),
		extensions: map[pp.ExtensionName]pp.Extension{
			pp.ExtensionNameMetadata: {ID: pp.MetadataExtendedID, Private: true},
			pp.ExtensionNamePex:      {ID: pp.PEXExtendedID},
		},
	}, langx.Compose(options...), OptionDefaultDHT))
}

// HeaderObfuscationPolicy ...
type HeaderObfuscationPolicy struct {
	Required  bool // Whether the value of Preferred is a strict requirement.
	Preferred bool // Whether header obfuscation is preferred.
}
