// Package interop is a harness for comparing how the torrent library and qBittorrent behave on the same
// set of custom torrents. it records, it does not judge: nothing here asserts what either client should do.
//
// a run is two phases over one generated corpus (see Spec, Generate):
//
//  1. qBittorrent seeds, the library downloads. everything the library does is recorded.
//  2. reset: new tracker, new clients, new data directories.
//  3. the library seeds, qBittorrent downloads. everything qBittorrent does is recorded.
//
// the clients never talk directly. a local tracker (Tracker) hands each one the address of a recording proxy
// (Proxy) in front of the other, so the peer wire is observed without root or tcpdump. each client is also
// pointed at a recording DHT node (DHTRecorder). see Differences for the side by side of the two phases.
//
// qBittorrent runs as a plain qbittorrent-nox process with a throwaway profile, driven through its web api.
// environment:
//
//	INTEROP_QBITTORRENT_BIN  path to qbittorrent-nox, default: looked up on PATH
//	INTEROP_REPORT           when set, the markdown report is written to this path
package interop
