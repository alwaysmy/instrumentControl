# Fake PSU plugin

P0 reference plugin. It has no physical I/O and is used to validate the host, lease, fencing, state, event and UI paths.

The host discovers `plugin.json`, starts `instrument-hub-plugin-fake.exe`, validates the initialize handshake, and communicates over length-prefixed JSON-RPC on stdio. The plugin can also run in-process when no plugin directory is configured.
