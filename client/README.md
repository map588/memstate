# @memstate/mcp

The MCP proxy of memstate. It speaks MCP over stdio to the agent and HTTP
to the `memstated` daemon in `../server/`, which holds the data in one
SQLite file on your machine.

Do not install this package from npm. The package with this name there is
the upstream project. See the [README](../README.md) of the repository for
the install, the settings, the seven tools and the daemon modes.

```bash
npm install
npm run build
node dist/index.js --test     # find or start a daemon, list the tools
node dist/index.js setup      # write the MCP config of your agents
node dist/index.js audit      # list the memories that break the write rules
node dist/index.js snapshot   # write the memories to MEMSTATE.md for git
```

## License

MIT.
