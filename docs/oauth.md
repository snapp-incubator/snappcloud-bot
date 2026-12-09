# Per-user OAuth for MCP

Both integrations are opt-in. Deploy them separately. The main bot serves AIon
requests. The dedicated Pardis bot connects individual Mattermost users to
Pardis MCP; it does not use SnappCloud's `mcp-authz` or cluster credentials.

## AIon calls the main bot

Enable the query API. For platform SSO, configure the issuer's signing keys and
the audience assigned to the gateway. This example uses a staging audience.

```yaml
api:
  enabled: true
aionOAuth:
  resource: https://bot.example.org/oauth/mcp
  issuer: https://sso.example.org/realms/platform
  jwksURL: https://sso.example.org/realms/platform/protocol/openid-connect/certs
  audience: ai-staging
  trustedAuthorizedParties: [ai]
```

Set the AIon connector's `upstreamUrl` to the resource URL and
`upstreamAuthType` to `oauth`. The gateway sends a user access token on each MCP
request. The bot checks the RS256 signature by key ID, issuer, expiry and
subject before MCP dispatch. It caches public keys for five minutes and
refreshes on a new key ID, with a rate limit on misses. A token must match the
configured audience or carry a signed `azp` matching an explicitly trusted
gateway client ID. Realms without a custom audience can configure only
`trustedAuthorizedParties`. Platform SSO requires outbound HTTPS to the signing
keys endpoint.

The optional `aionOAuth.subjectUsers` map binds immutable SSO subject IDs to
OpenShift usernames. Otherwise the bot uses the signed `preferred_username`
when available, falling back to the signed subject. When OpenShift usernames
differ from the subject and the gateway omits `preferred_username`, configure
the mapping for those users. Enable this mode with an issuer whose username
claim is directory-controlled. Cluster authorization uses the existing
`mcp-authz` resolver and its OpenShift group lookups.

For an issuer that provides opaque tokens, the existing introspection
configuration uses `introspectionURL`, `clientID`, `scope` and
`AION_INTROSPECTION_SECRET` with the resource URL as token audience. OpenShift
clients use the existing `/mcp` endpoint.

## The Pardis bot calls the user's MCP server

The Pardis bot runs beside MCP on the same ECS, in its own Compose project and
network. It uses MCP's existing private HTTPS endpoint. Set the resource to
the exact `MCP_RESOURCE_URL`.

```yaml
api:
  enabled: false
  addr: ":8081"
pardisOAuth:
  resource: https://pardis.example.org/mcp
  callbackURL: https://bot.example.org/oauth/callback
  storeDir: /data/oauth
```

On startup the bot reads MCP's OAuth metadata and registers a public client
with `mcp:tools`, authorization-code and refresh-token grants and the exact
HTTPS callback. Registration is persisted on the encrypted bot volume and
reused across restarts. Authorization requests use PKCE S256 and the exact MCP
resource. No static client ID or client secret is configured. MCP, Central
Auth, IAM and GitLab keep their own credentials and access checks.

The bot verifies MCP's protected-resource and authorization-server metadata
before it registers a client. OAuth and MCP tools use the same verified
HTTPS transport. `caFile` optionally adds a trusted CA.

Set `PARDIS_OAUTH_STORAGE_KEY` to a base64-encoded 32-byte random key. Persist
`storeDir` on a private volume for the single bot replica. Supply the usual
Mattermost and LLM configuration, empty `authz.regions`, `agent.clusters` and
`agent.globalServers`, and disable the query API, schedules, alerts and
best-practice reports. The dedicated `api.addr` listener (default port 8081)
serves `GET /oauth/callback` and `GET /readyz`. Exclude callback query strings
from proxy logs.

In a one-to-one bot DM send `connect pardis`, follow the link within five
minutes, then ask a cloud question. Login uses one-time state and verifies the
Pardis identity against the user's Mattermost email. Both services must report
the same directory-managed email. By default Mattermost must also report
`email_verified: true`. Some directory-backed Mattermost installations omit
that field entirely; only for those installations set
`pardisOAuth.trustDirectoryEmail: true` to accept the configured nonempty
directory email. MCP identity matching is still enforced on every question.
A pending sign-in is cancelled
by a restart, a new sign-in, or a disconnect command. The bot stores grants
encrypted per Mattermost account and saves rotated refresh grants under a
per-account lock. Users who previously linked through a static OAuth client
must sign in once with the registered public client.

The bot exposes MCP's currently enabled tools and passes its initialization
instructions to the reasoning model. It does not duplicate MCP's viewer/admin
or operation approval checks. The MCP controls each user's effective access.
An MCP `401` clears the rejected grant. An authorization denial or temporary
MCP, Central Auth or refresh error preserves the grant. For follow-ups, the
bot keeps prior user questions and fetches MCP results using current access. Send
`disconnect pardis` to revoke MCP's session and remove its local credentials.
If revocation is unavailable, retry when the issuer recovers.
