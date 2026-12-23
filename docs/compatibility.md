# Microsoft Graph Mail compatibility

The compatibility target is the common application-only mail workflow. The API
base is `/v1.0`; `{user}` is an email address and `{id}` is a Mailpit database ID.

| Graph route | Status | Mailpit mapping |
|---|---|---|
| `POST /{tenant}/oauth2/v2.0/token` | Supported | local static bearer token |
| `GET /users/{user}/mailFolders` | Supported | well-known root folder list, including Deleted Items |
| `GET /users/{user}/mailFolders/{folder}` | Supported | computed unread count |
| `GET /users/{user}/mailFolders/{folder}/childFolders` | Supported | configured direct children of Inbox |
| `GET /users/{user}/mailFolders/{folder}/messages` | Supported | messages/tags |
| `GET /users/{user}/messages` | Supported | messages addressed to/from user |
| `GET /users/{user}/messages/{id}` | Supported | message + headers |
| `GET /users/{user}/messages/{id}/$value` | Supported | raw RFC 822 source |
| `PATCH /users/{user}/messages/{id}` | Supported | read state and UTF-8-safe category tags; on a draft only, `subject`, `body`, `toRecipients`, `ccRecipients`, `bccRecipients` (replacement copy, stable ID) |
| `POST /users/{user}/messages/{id}/createReply` | Supported | reply draft tagged `graph-draft` in the source conversation; nothing is sent |
| `POST /users/{user}/messages/{id}/move` | Supported | inbox, drafts, sentitems, deleteditems, configured folders |
| `POST /users/{user}/messages` | Supported | captured message tagged `graph-draft` |
| `POST /users/{user}/sendMail` | Supported | captured message tagged `graph-sent` |
| `POST /users/{user}/messages/{id}/reply` | Supported | captured threaded reply tagged `graph-sent` |

Built-in root folders are `inbox`, `drafts`, `sentitems`, and `deleteditems`;
`deleted items` is accepted as an alias for `deleteditems`. Additional folders
are configured with `MAILPIT_GRAPH_FOLDERS` and exposed as direct children of
Inbox. Built-in names are reserved and ignored in custom folder configuration.
Each configured folder has a deterministic, URL-safe opaque ID distinct from
its display name; display names may contain literal `/` characters. Folder
state is stored as readable ASCII Mailpit tags. Lifecycle categories use the
same representation and are mapped back to their exact Graph spelling. On
startup, legacy Base64URL tags are migrated to readable tags and removed. The
message list honors
`$top`, `$skip`, ascending `$orderby`, `receivedDateTime ge ...`, and
`conversationId eq '...'`. Other OData expressions are ignored.

Moving a message to Deleted Items only updates its Mailpit tags. Moving it to
another folder, including Inbox, removes the Deleted Items tag while preserving
category tags, read state, and the Mailpit message ID. This is a folder-state
simulation: it does not permanently delete the Mailpit message.

## Reply drafts

`createReply` stores a draft from the mailbox to the source's `Reply-To` (or
sender), with the subject `RE: <source subject>`, `In-Reply-To` on the source,
`References` extending the source's own chain, and the source's
`conversationId` (`X-Graph-Conversation-ID`). A source without any usable
address answers `400 ErrorInvalidRecipients`.
It answers `201` with `isDraft: true` and `parentFolderId: drafts`; an unknown
source, or one that belongs to neither side of the `{user}` mailbox, answers
`404 ErrorItemNotFound`. Optional `comment` and `message` fields fill the draft.

Mailpit messages are immutable. A `PATCH` that changes a draft's subject,
body or recipients therefore stores a replacement copy (thread headers, tags
and categories kept) and deletes the previous one. The draft keeps a stable
Graph ID (`draft-…`, carried in `X-Graph-Draft-ID`), so every later request
addresses the current copy, like an Exchange immutable ID. Each copy carries a
revision (`X-Graph-Draft-Revision`); the copy is stored before the previous one
is deleted, and updates of one draft are serialised. A failed copy leaves the
draft unchanged; a failed deletion leaves an older revision that listings hide
and the next request on the draft deletes. A draft is rewritten only through
its own mailbox (sent from it, in Drafts).

`GET`, `GET …/$value` and `PATCH` of a message that belongs to neither side of
the `{user}` mailbox answer `404 ErrorItemNotFound`. Content updates on
a message that is not a draft answer `400 ErrorInvalidPropertyUpdateSentMessage`.
Neither route sends: no message is tagged `graph-sent`.

## Field mapping

| Microsoft Graph | Mailpit |
|---|---|
| `id` | database `ID`, or the stable `X-Graph-Draft-ID` of a reply draft |
| `isDraft` | `graph-draft` tag |
| `internetMessageId` | `MessageID` |
| `receivedDateTime` | `Created` / `Date` |
| `isRead` | `Read` |
| `categories` | `Tags` |
| `bodyPreview` | `Snippet` or first 250 text characters |
| `hasAttachments` | attachment count |

`conversationId` is deterministic: it uses the explicit
`X-Graph-Conversation-ID`, otherwise the root `References`/`In-Reply-To` ID,
otherwise the message ID, hashed with SHA-256 and truncated to 128 bits. Messages
sent through this sidecar preserve their supplied conversation ID.

## Intentional differences

- The OAuth endpoint does not validate scopes, sign JWTs, or emulate Entra ID.
- There are no permissions, subscriptions, delta queries, webhooks, throttling,
  mailbox rules, attachment CRUD, or multi-tenant isolation.
- A Mailpit database is one shared test store. The `{user}` path filters messages
  by recipient or sender; it is not an access-control boundary.
- `sendMail` captures a message in Mailpit. It does not deliver to Microsoft 365.
- `PATCH` operations are sequential and are not transactionally atomic.
- Configured folders model one level below Inbox; arbitrary nested custom folder
  hierarchies are not implemented.
