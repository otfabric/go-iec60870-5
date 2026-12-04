# Upgrading

What an application changes, if anything, when it moves to a release with
a `### Breaking` section in [RELEASE.md](../RELEASE.md).

## v0.13.0

IEC 62351-5 (`sec`).

- **`KeyStore.Save` no longer runs under the Endpoint's lock.** It runs on
  a goroutine of the Endpoint, one call at a time, and the call that
  changed the keys waits for it at most `Settings.SaveTimeout` (default
  1 s). A store that relied on being called on the protocol goroutine (a
  goroutine-local or thread-affine client) must not. A store that may take
  longer than the default sets `Settings.SaveTimeout`; the wait holds the
  connection's protocol goroutine, so keep it well below the remote
  station's reply timeout.
- **Key changes can be refused while a save is uncertain.** After a `Save`
  that did not return within `SaveTimeout`, Update Key Change and Session
  Key Change messages are discarded with `sec.ErrKeyStoreUncertain` until
  a save of the current state returns nil. Watch for the events
  `KEY_STORE_UNCERTAIN` and `KEY_STORE_RECONCILED`, and for
  `Status.StoreUncertain`. A store that can make its write conditional
  implements `sec.FencedKeyStore` (`SaveNewer`, comparing
  `State.Generation`); a store that embeds `sec.MemoryStore` is not one
  unless it implements `SaveNewer` itself.
- **A configured `Config.Rand` is read outside the lock, and fails
  closed.** A source that does not answer within `Settings.RandTimeout`
  (default 1 s) or fails makes the operation that needs random data fail
  with `sec.ErrRandomSource` and reports `RANDOM_SOURCE_ERR`; it no longer
  panics, and `crypto/rand` is never used in its place. A slow source (an
  HSM) sets `Settings.RandTimeout`. Without `Config.Rand` nothing changes.
