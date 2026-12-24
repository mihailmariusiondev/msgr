# Endpoints and protocols behind msgr

Everything msgr talks to, taken from the code it links. Nothing here comes from packet captures of a browser.

- **messagix**: `go.mau.fi/mautrix-meta/pkg/messagix`, mautrix-meta commit `fbdd78fbb9ed4105552cc6d1708d3164e8afa45e` (10 Dec 2026).
  Paths below are relative to `pkg/messagix/` of that commit, as `file:line`.
- **whatsmeow**: `go.mau.fi/whatsmeow` commit `2e604102efac` (the one mautrix-meta pins). Paths are relative to the module root.
- **msgr** itself: `internal/...` paths in this repository.
- "live" marks what the opt-in live pass watched work. Unmarked rows are read from the code only.

Meta rotates doc ids, LightSpeed schemas and the web client revision often. When a request starts failing, bump the `go.mau.fi/mautrix-meta`
version (`go get go.mau.fi/mautrix-meta@main`, copy the `replace github.com/imroc/req/v3` line from its `go.mod`); do not patch ids by hand.

## 1. Two transports, one account

| Transport | Carries | Library |
|---|---|---|
| LightSpeed (LS): HTTP page load + GraphQL + the `gateway.facebook.com` websocket | inbox, thread list, contacts, non-encrypted chats, reactions on those | messagix |
| Armadillo / MAW: websocket `web-chat-e2ee.facebook.com`, Signal protocol | end-to-end encrypted chats (the default for new personal chats) | whatsmeow, driven by messagix |

msgr uses the web (`types.Facebook`) platform: cookies `c_user`, `xs`, `datr` from facebook.com (`cookies/cookies.go:48`), copied from the user's Chrome profile Cookies file (`internal/chrome`) when the store has none or they are dead.
The native Messenger Lite (password) login also exists in messagix (`messengerlite.go`, `messengerlite_sso.go`) and is not used.

## 2. Hosts

Source: `endpoints/facebook.go:11-35` (web) and `:48-57` (Messenger Lite, unused).

| Name in code | URL | Used for |
|---|---|---|
| `base_url` | `https://www.facebook.com` | Origin / Referer of every request (`:19`) |
| `messages` | `https://www.facebook.com/messages` | the page load that bootstraps everything (`:23`) |
| `thread` | `https://www.facebook.com/messages/t/` | Referer for uploads (`:24`; `httpclient/mercury.go:106`) |
| `graphql` | `https://www.facebook.com/api/graphql/` | GraphQL POST (`:26`) |
| `media_upload` | `https://www.facebook.com/ajax/mercury/upload.php?` | LS attachment upload (`:27`) |
| `web_push` | `https://www.facebook.com/push/register/service_worker/` | defined, not used by msgr (`:28`) |
| `cookie_consent` | `https://www.facebook.com/cookie/consent/` | consent walls (`:25`) |
| `dgw_lightspeed` | `wss://gateway.facebook.com/ws/lightspeed` | LightSpeed websocket (`:30`, `client.go:94`) |
| `e2ee_ws_url` | `wss://web-chat-e2ee.facebook.com/ws/chat` | encrypted-chat websocket (`:32`) |
| `icdc_register` | `https://reg-e2ee.facebook.com/v2/fb_register_v2` | encrypted-chat device registration (`:33`) |
| `https://gateway.facebook.com/lightspeed` | HTTP stream | "native mailbox", only with `Config.NativeMailbox` (`nativemailbox.go:26`); msgr leaves it off |
| `https://rupload.facebook.com/<ns>/<entity>` | resumable upload | Messenger Lite attachments (`httpclient/rupload.go:95`); not used |
| `https://www.facebook.com/api/graphql` + `https://meta-ohttp-relay-prod.fastly-edge.com/` | receiver-fetch media (stickers) | `receiverfetch.go:234,250` |
| `https://b-graph.facebook.com/...`, `https://graph.facebook.com/v2.10`, `https://m.facebook.com/mreg`, `https://web.facebook.com/messaging/lightspeed/cat` | Messenger Lite login, push, CAT | `endpoints/facebook.go:48-56`, `messengerlite_sso.go:144,219,300`, `nativepush.go:96,122`; not used |

E2EE media hosts are not static: whatsmeow asks the encrypted-chat socket for them (section 6).

Every request carries the fixed Chrome client identity from `useragent/useragent.go:4-12` (UA string, `Sec-CH-UA`, platform Linux) and
Chrome-like HTTP settings from the `github.com/beeper/req/v3` replace (go.mod `replace github.com/imroc/req/v3 => github.com/beeper/req/v3`).

## 3. Bootstrapping: the page load (live)

`(*Client).LoadMessagesPage` (`client.go:190`) does one `GET https://www.facebook.com/messages` with browser-like headers
(`httpclient/http.go:657-678` fetchPageData, `:680` BuildHeaders) and parses the HTML (`httpclient/js_module_parser.go:106-163`):

- `<script id="envjson">` and `__eqmc`, plus every `data-sjs` bbox `require` module (`js_module_parser.go:126-163`) yield the **browser config table**
  (`httpclient/modules.go`): `CurrentUserInitialData` (account id, name, app id), `MessengerWebInitData` (session id, app id,
  **crypto auth token** `CryptoAuthToken.EncryptedSerializedCat` + expiry), `DGWWebConfig.AppID`, `SiteData` (client revision, spin_r/b/t),
  `LSD`/`DTSG` tokens (`httpclient/http.go:315-326,724`), `MqttWebDeviceID.ClientID`, `LSPlatformMessengerSyncParams`, LightSpeed `VersionID`.
- The page embeds the first LightSpeed table (`LSPlatformGraphQLLightspeedRequestQuery` data, `modules.go:203-213`), which is the initial inbox.
- Login failures surface here: `USER_ID":"0"` becomes `ErrUserIDIsZero` (`js_module_parser.go:117`); checkpoint / challenge / consent /
  suspension redirects become `ErrCheckpointRequired`, `ErrChallengeRequired`, `ErrConsentRequired`, `ErrAccountSuspended`, and HTTP 429 `ErrRateLimited`
  (`httpclient/http.go:399-413`). msgr starts its 12 h cooldown on those (`internal/meta/send.go` `Blocked`).
- If the page lacks LightSpeed data, `setupConfigs` syncs databases 1, 2, 95 via GraphQL (`configs.go:41-58`).

The whole state (configs, sync cursors, packet counter) is serialisable: `DumpState` (`client.go:147`) / `LoadState` (`:165`), valid for
`MaxCachedStateAge` = 24 h (`client.go:162`). msgr stores it in `session.json` so a restart skips the page load (live: second process printed `Loaded state`).

## 4. GraphQL (POST `/api/graphql/`)

`(*HTTPClient).MakeGraphQLRequest` (`httpclient/graphql.go:192-253`): form body with `fb_dtsg`, `lsd`, `jazoest`, `__spin_*`, `fb_api_caller_class`
(`RelayModern`), `fb_api_req_friendly_name`, `variables`, `doc_id` (or `client_doc_id` when the doc has one), `server_timestamps=true`
(`httpclient/http.go:300-360`, `NewHTTPQuery` at `:360`). Headers: `x-fb-friendly-name`, `x-fb-lsd`, `origin`, `referer`, `sec-fetch-*`.
The reply starts with the anti-JSON prefix `for (;;);`, stripped at `graphql.go:251`.

Doc ids (`graphql/docs.go`; line = the entry). Those msgr reaches in its v1 flows are marked **used**.

| Doc (friendly name) | doc_id | line | Purpose |
|---|---|---|---|
| `MAWCatQuery` | 29559957360285299 | 72 | **used**: refresh the crypto auth token for the E2EE socket (`e2ee-client.go:69-100`) |
| `LSPlatformGraphQLLightspeedRequestQuery` | 9697184873702141 | 62 | **used** only when the page has no sync data: run LS sync requests over HTTP (`httpclient/graphql.go:255-300`, `syncManager.go:266-316`) |
| `LSPlatformGraphQLLightspeedRequestForIGDQuery` | 6195354443842040 | 67 | Instagram variant, not used |
| `OhaiWebClientMessengerConfigsQuery` | 25661686400163633 | 77 | client configs |
| `MessagingWebACSGraphQLServerProviderConfigQuery` / `...TokenIssuanceQuery` | 34400859499527881 / 26385769824353967 | 81 / 85 | anonymous credentials (ACS) |
| `MSGRMediaReceiverFetchDeidentifiedQuery` | 26354607094238870 | 89 | receiver-fetch media/stickers (`receiverfetch.go`) |
| `CometStickerPickerCardQuery`, `useCometStickerPickerTrayPacksPaginationQuery`, `CometStickerPickerPackContentRootQuery`, `CometStickerPickerPackContentPaginationQuery` | 28475074195489368, 28388851920775024, 25236323532672635, 32176334508681942 | 94-106 | sticker tray (`stickers.go`) |
| `EBAddDeviceGraphQLEBFetchVirtualDeviceInfoQuery`, `EBAddDeviceMutation` | 27078903168382564, 26934669346130743 | 19, 23 | secure-history device enrolment (`securehistory/enrollment.go:140`) |
| `EBBatchRequestResignCdnUrlQuery` | 24784488421147370 | 28 | re-sign CDN urls (`securehistory/resign.go`) |
| `EBMessageRangeQueryForThreadsQuery` | 28543107645309813 | 32 | encrypted history ranges (`securehistory/history.go:188`) |
| `EBMinosFetchContactKeysQuery`, `EBMinosUploadMessagesMutation` | 26531892553066563, 39866297732983438 | 36, 40 | minos key fetch / sent-message backup upload (`securehistory/minos_upload.go:39,315`) |
| `useMWEncryptedBackupsFetchBackupIdsV2Query` | 25220416984279164 | 44 | list PIN backups (`securehistory/vesta.go:96`) |
| `VestaServerGraphQLLoginProviderInitQuery`, `...BeginLoginMutation`, `...FinishLoginMutation` | 28587565877599806, 28781838094734033, 28557176640587196 | 48, 52, 57 | OPAQUE PIN login to recover the backup key (`securehistory/vesta.go:106`, call at `:177`) |
| `IGD*` / `PolarisDirect*` / `IGDirect*` (Instagram Direct), 40 entries | see file | 110-259 | Instagram only; msgr does not use them |

msgr's `history restore` is a stub (`internal/...` `cmd/msgr/ops.go`): the Vesta/minos rows above are the endpoints it would need.

## 5. LightSpeed websocket (live)

### 5.1 Connection (DGW)
`dgw.Socket.Connect` (`dgw/socket.go:202-233`) dials `wss://gateway.facebook.com/ws/lightspeed` with the query built at `dgw/socket.go:532-555`:
`x-dgw-appid` (from `DGWWebConfig.AppID`, `configs.go:13`), `x-dgw-appversion=0`, `x-dgw-authtype=1:0` (Facebook web), `x-dgw-version=5`,
`x-dgw-uuid` (user id), `x-dgw-tier=prod`, `x-dgw-loggingid` (random uuid), `x-dgw-deviceid` (random uuid, `:55`).
Headers (`:519-530`): `cookie` (all session cookies), `user-agent`, `origin: https://www.facebook.com`, `sec-fetch-dest: empty`, `sec-fetch-mode: websocket`, `sec-fetch-site: same-site`.
Close status 401-like (`dgw.CloseStatusUnauthorized`) ends the connection loop as permanent (`client.go:290-296`); other errors reconnect with
exponential backoff capped at 5 min (`client.go:41,300-330`).

### 5.2 DGW frames
Binary frames, types in `dgw/frames.go:112-129`: Empty 2, Drain 3, Deauth 4, SmallAck 7, Ping 9, Pong 10, Ack 12, Data 13, EndOfData 14,
EstabStream 15, EndOfDataWithReason 16, ExtendedData 17. Streams multiplex requests: persistent streams for the sync databases
(`dgw/persistentstream.go`, `syncManager.go:165`), one-off streams for task requests (`dgw/oneoffstream.go`, used by `socket.go:234`).
Ping/pong timeouts: `dgw/socket.go:187,259-260` (`AckTimeout` 5 s, `ResponseTimeout` 30 s).

### 5.3 Sync
On connect (`socket.go:51-80`): `canSendMessages` is set; on first connect `sendInitialThreadFetch` (`:82`) sends `FetchThreadsTask` for sync groups 1 and 95
per parent thread key; `ensureSyncedSocket` syncs databases `1, 2, 95, 104` (`socket.go:32`, `syncManager.go:80-240`); then `ConnectedEvent`
(first time) or `ReconnectedEvent`. Each sync request is `{"database": id, "last_applied_cursor": ..., "sync_params": ..., "version": <LS version id>}`
(`syncManager.go:122-240`); the cursor lives in the dumped state.

### 5.4 Request/response envelope
A task request is `SocketLSRequestPayload{app_id, payload, request_id, type}` (`socket.go:42-47,212-226`), `type` 3 = task with reply, 4 = fire and forget
(`socket.go:234-239`). `payload` is the JSON from `TaskManager.FinalizePayload` (`taskManager.go:25-34`):
`{"epoch_id": <ms<<22|rand>, "tasks": [...], "version_id": "<LS version>", "data_trace_id": ""}`; each task is
`{"failure_count": null, "label": "<id>", "payload": "<json string>", "queue_name": ..., "task_id": n}` (`socket/task.go:51-57`, `taskManager.go:41-65`).
The reply is `PublishResponseData{request_id, payload, sp, target}` (`socket.go:191-210`); `payload` is a LightSpeed program, decoded into an `LSTable`
by `lightspeed/decode.go` (`NewLightSpeedDecoder(...).Decode`, called at `socket.go:206-208`). The same program format is embedded in the page load (section 3).

### 5.5 Task labels (`socket/task.go:7-44`)
`SendMessageTask` 46 (`socket/threads.go:12`), `SendReactionTask` 29 (`socket/messages.go:12`), `FetchThreadsTask` 145, `FetchMessagesTask` 228,
`DeleteMessageTask` 33, `DeleteMessageMeOnlyTask` 155, `EditMessageTask` 742, `ThreadMarkRead` 21, `UpdatePresence` 3, `CreateThreadTask` 209,
`CreateWhatsAppThreadTask` 388, `CreateGroupTask` 130, `AddParticipantsTask` 23, `RemoveParticipantTask` 140, `UpdateAdminTask` 25, `RenameThreadTask` 32,
`SetThreadImageTask` 37, `MuteThreadTask` 144, `DeleteThreadTask` 146, `AcceptMessageRequestTask` 66, `CreatePollTask` 163, `UpdatePollTask` 164,
`GetContactsTask` 452, `GetContactsFullTask` 207, `SearchUserTask` 30, `SearchUserSecondaryTask` 31, `FetchAdditionalThreadData` 733,
`FetchCommunityMemberList` 355, `SendReactionV2` 604, `ReportThreadViewOpen` 605, and others. msgr sends only `SendMessageTask` and `SendReactionTask`
(plain chats; **not verified live**: the live pass only has encrypted chats), via `ExecuteTasks` (`threads.go:13-41`).
`SendMessageTask` fields: `thread_id`, `otid`, `source`, `send_type`, `sync_group`, `text`, `initiating_source`, ... (`socket/threads.go:12-38`);
the confirming row is `LSReplaceOptimsiticMessage` matched by `OfflineThreadingId` (see msgr `internal/meta/send.go` sendLS).

### 5.6 Table rows msgr stores (`table/`)
`LSDeleteThenInsertThread` / `LSUpdateOrInsertThread` (`table/threads.go:41,493`), `LSVerifyHybridThreadExists` / `LSUpdateThreadAuthorityAndMappingWithOTIDFromJID`
(`:740,763`, maps a legacy thread key to the encrypted chat's id), `LSDeleteThenInsertContact` / `LSVerifyContactRowExists` (`table/contacts.go:44,3`),
`LSUpsertMessage` / `LSInsertMessage` (`table/messages.go:12,274`), `LSInsertAttachment` (`table/attachments.go:3`), `LSDeleteMessage` (`:179`),
`LSUpsertReaction` (`:362`). Captured live from a plain group (v0.1.2): a group created while connected arrives as `LSVerifyThreadExists` +
`LSApplyNewGroupThread` (type `GROUP_THREAD` 2) and its name as `LSSyncUpdateThreadName`, never as `LSDeleteThenInsertThread`; documents, videos and audio
arrive as `LSInsertBlobAttachment` (`table/attachments.go:391`), images as `LSInsertAttachment`; shared links and posts are `LSInsertXmaAttachment` (`:191`), their address in `LSInsertAttachmentCta` (`:494`), stored as kind `card`, not captured live; a taken-back reaction is `LSDeleteReaction`. Thread types that mean "encrypted": `ENCRYPTED_OVER_WA_ONE_TO_ONE` 15, `ENCRYPTED_OVER_WA_GROUP` 16 (`table/enums.go:277-278`).

## 6. Encrypted chats (Armadillo over whatsmeow) (live)

### 6.1 Device registration, once per account
`RegisterE2EE` (`e2ee-register.go:103-147`) POSTs form data to `icdc_register` (`https://reg-e2ee.facebook.com/v2/fb_register_v2`, headers at `:52-70`):
`fbid`, `fb_cat` (the crypto auth token from the page load), `app_id`, `device_id` (random uuid, kept as `store.Device.FacebookUUID`),
`e_regid`, `e_keytype`, `e_ident`, `e_skey_id`, `e_skey_val`, `e_skey_sig` (Signal registration id, identity key, signed pre-key; base64).
Reply `ICDCRegisterResponse{icdc_success, product, status, type, wa_device_id}` (`:35-41`); 401 = `ErrICDCUnauthorized` (`:33`).
The device JID is `<fbid>.0:<wa_device_id>@msgr` (`types.MessengerServer = "msgr"`, whatsmeow `types/jid.go:28`). msgr keeps keys in `device.db`
(whatsmeow `store/sqlstore`) and the device id in `session.json` (live run: device #3).

### 6.2 Socket
`PrepareE2EEClient` (`e2ee-client.go:37-60`) builds a `whatsmeow.Client` with `MessengerConfig{UserAgent, BaseURL, WebsocketURL}`; whatsmeow dials
`wss://web-chat-e2ee.facebook.com/ws/chat` with `Origin: https://www.facebook.com` (whatsmeow `client.go:595-602`) and runs the Noise
`Noise_XX_25519_AESGCM_SHA256` handshake (`socket/constants.go:27`, `handshake.go:35`). The login payload is `getClientPayload`
(`e2ee-client.go:117-157`): product `MESSENGER`, platform `BLUE_WEB`, `fb_cat`, `fb_user_agent`, username = fbid, device = `wa_device_id`, `connect_reason USER_ACTIVATED`, `pull true`.

### 6.3 CAT refresh
When the server asks for a fresh token, whatsmeow calls `RefreshCAT` = `refreshCAT` (`e2ee-client.go:69-100`): GraphQL `MAWCatQuery` (section 4)
reply `data.secure_message_over_wa_cat_query` -> `CryptoAuthToken`. It refuses more than three needless refreshes (`:78-96`).

### 6.4 Sending and receiving
- Send: `(*whatsmeow.Client).SendFBMessage` (whatsmeow `sendfb.go:45`) wraps a `waConsumerApplication.ConsumerApplication` payload in
  `waMsgApplication.MessageApplication` (framing version constants `sendfb.go:37-41`), Signal-encrypts per recipient device and sends the `message` stanza.
  Text = `ConsumerApplication_Content_MessageText`, media = `Image/Video/Audio/DocumentMessage`, reaction = `ReactionMessage{key, text}`
  (mautrix-meta `pkg/connector/handlematrix.go:295-380`, `pkg/msgconv/to-whatsapp.go:59-185`; msgr `internal/meta/send.go`). Stanza ids are web-style:
  `otid &^ (0x1f<<17)` (`handlematrix.go:70-78`). Live: text, document and reaction round trips between the two accounts.
- Receive: `events.FBMessage` (whatsmeow `types/events/events.go:353`), also `UndecryptableMessage`, `Receipt`, `Connected`, `CATRefreshError`, `LoggedOut`.
  msgr maps them in `internal/meta/convert.go` (mirrors `pkg/connector/handlewhatsapp.go:24-60` and `pkg/msgconv/from-whatsapp.go:490-560`).
- Rate limit: `whatsmeow.ErrIQRateOverLimit` (`errors.go:198`) triggers msgr's cooldown.

### 6.5 Media
- Upload: `(*whatsmeow.Client).Upload` (whatsmeow `upload.go:73`). First an IQ `w:m` / `media_conn` on the E2EE socket returns `auth`, TTL and a host list
  (`mediaconn.go:60-97`). Then `POST https://<host>/wa-msgr/mms/<type>/<token>?auth=...` (`upload.go:244-290`: prefix `wa-msgr/mms` for Messenger,
  `Origin`/`Referer` = `BaseURL`). The result (`DirectPath`, `MediaKey`, `FileSHA256`, `FileEncSHA256`, `ObjectID`) goes into a `WAMediaTransport`.
  Messenger refuses media without a thumbnail block (`to-whatsapp.go:326-333`); msgr sends a 400x400 placeholder block.
- Download: `DownloadFB` (whatsmeow `download.go:245`): `GET https://<host><directPath>&hash=...&mms-type=...&__wa-mms=` (`download.go:285`) and
  AES-CBC/HMAC decrypt with the media key. msgr stores the transport (base64 protobuf) in `messages.media_json`. Live: a document sent A to B downloaded and compared byte for byte.

### 6.6 Encrypted groups (live)
Messenger's web client and messagix only create plain groups (`CreateGroupTask`, section 5). An encrypted group is a WhatsApp-style group on the same E2EE socket:
`(*whatsmeow.Client).CreateGroup` (whatsmeow `group.go:57`) sends an IQ `w:g2` / `set` to `g.us` with `<create subject=...>` and one `<participant jid="<fbid>@msgr">` per member
(the creator is added implicitly). The reply is the group info, JID `<id>@g.us`; `msgr group create` stores it and sends/reacts/downloads with the same
`SendFBMessage` calls as a one-to-one chat (reaction keys carry the author as `participant`). Members learn about the group from `events.JoinedGroup`
(the only place its name arrives) and from its first message. Names are limited to 25 characters (whatsmeow `group.go:37`).

### 6.7 Encrypted history (not wired in msgr)
Devices registered after a message was sent never receive it. The recovery path is `securehistory` (section 4): `GetBackup` (`vesta.go:96`),
`RecoverPIN` (`vesta.go:106`, OPAQUE over the Vesta GraphQL docs), `AddDevice` (`enrollment.go:140`), `FetchMessages` (`history.go:188`).

## 7. Plain-chat attachments (LS)

`SendMercuryUploadRequest` (`httpclient/mercury.go:83-130`): multipart `POST https://www.facebook.com/ajax/mercury/upload.php?<http query>`;
the reply (anti-JS prefix) holds the attachment fbid, then sent as `AttachmentFBIds` of `SendMessageTask`. Not wired in msgr v1: `send file` to a plain chat exits with an explanation.
Receiving plain attachments: `LSInsertAttachment` and `LSInsertBlobAttachment` carry `PlayableUrl` / `PreviewUrl`; msgr downloads them with a plain GET.
`messagix.Client.Connect` is not idempotent: a second call cancels the running connection loop and rebinds it to the new context, so msgr dials the LightSpeed socket once per session.

## 8. Logout

`(*FacebookMethods).Logout` (`facebook.go:109`) POSTs to `https://www.facebook.com/logout/` (messenger.com host only; `endpoints/facebook.go:37-40`).
msgr never calls it, because the cookies are shared with the user's browser. `msgr auth logout` deletes local files; with `--remote` it first removes its own
encrypted-chat device with an IQ `fbid:devices` / `remove` on the E2EE socket (whatsmeow `client.go:761-800`). Watched live on 10 Dec 2026: after that removal the
Facebook web session behind the cookies (the browser's too) was logged out ("xs cookie was deleted"), so treat it as ending the session.

## 9. Marketplace (live, 11 Dec 2026)

A buyer who presses "Message seller" on a listing creates a LightSpeed thread of type `MARKETPLACE` (5, `table/enums.go:269`). Captured live, both accounts:
- Buyer: `LSApplyNewGroupThread` (type 5, `ParentThreadKey` -12), `LSVerifyThreadExists` (type 2, parent -12), `LSSyncUpdateThreadName` (`<buyer> · <listing title>`),
  `LSSetThreadImageURL` (the listing photo), then `LSInsertMessage` rows: an admin "started this chat", Meta's scam-review notice, the buyer's text.
- Seller: only `LSApplyNewGroupThread` (type 5, parent -2) and participant rows. No message, name or follow-up message reaches the socket.
- Neither the price nor the listing id appears in any table. The page load lists the folders that already hold threads (`ParentThreadKey` -1, -28 on the seller's account, -1, -12 on the buyer's): a seller whose Marketplace folder was empty at page load never sees -2 there.
- `FetchThreadsTask` with `ParentThreadKey` -2 / -12, `ReferenceActivityTimestamp` 9999999999999, the sync-group-1 cursor and `SyncGroup` 1 (the same task the initial load sends, `messagix/socket.go:93`) returns
  `LSDeleteThenInsertThread` (type 5) and `LSUpsertMessage` rows for the Marketplace threads; msgr sends it for both folders at `sync` start, after a live type-5 thread, and every `--market-poll` in `--follow`.
- Text: the plain `SendMessageTask` (section 5) works unchanged in a Marketplace thread. Files: `SendMercuryUploadRequest` (section 7) then `SendMessageTask` with `SendType` MEDIA and `AttachmentFBIds` (`internal/meta/market.go`).
- Mark read: `ThreadMarkReadTask{thread_id, last_read_watermark_ts, sync_group}` (`socket/threads.go:208`); a state-less page load afterwards reports `LastReadWatermarkTimestampMs` equal to the last activity.
- Age wall: accounts that have not confirmed their age in the Facebook app cannot message a seller; the web page only says "Use the Facebook app to verify your age".

## 10. Message requests (live, 12 Dec 2026)

A group created by someone with no relation to a member lands in that member's message requests (the web client: Requests), and Meta holds its end-to-end encrypted
messages until the member accepts it. The page load and the initial fetch never list that folder (`LSThreadsRangesQuery` only has -1 and -12 for such an account).
- `FetchThreadsTask` with `ParentThreadKey` -2 (the "other" folder; Marketplace seller threads live there too) and `SyncGroup` 1 returns plain requests
  (`LSDeleteThenInsertThread` with `FolderName` "other"); with `SyncGroup` 95 and no cursor it returns the encrypted ones: `LSUpdateOrInsertThread` (type 16, folder "other"),
  `LSVerifyHybridThreadExists` (Facebook thread key -> group id). Probes of `ParentThreadKey` 1, 2, 3, -3, -4 in both groups returned nothing. msgr fetches -2 in both groups (`folderTasks`, `internal/meta/market.go`).
- Every request thread comes with `LSDeleteThenInsertMessageRequest{thread_key, ?, status}`; status 1 = request (mautrix-meta `handleDeleteThenInsertMessageRequest`). msgr stores it as `chats.request`.
- Accept: `AcceptMessageRequestTask{thread_key, sync_group}` (label 66, `socket/threads.go:376`; mautrix-meta `HandleMatrixAcceptMessageRequest`): an encrypted thread is accepted
  in sync group 95 under its Facebook thread key (`chats.thread_key`), a plain one in group 1. Watched live: afterwards the group left the -2 fetch and showed in the member's normal chat list in the web client.
- Not recovered: messages held while the member's devices were different (a device registered after they were sent never gets them; the web client keeps showing "Waiting for this message").

## 11. Chat management (live)

Everything below was run in the live pass, the second side reading the result.

| Feature | Transport | Call | Notes |
|---|---|---|---|
| Edit (plain chat) | LS | `EditMessageTask` (label 742): `message_id`, `text` | answers `LSEditMessage`; the other side gets it as `LSEditMessage` too (`internal/meta/convert.go`) |
| Edit (encrypted) | E2EE | `ConsumerApplication_Content_EditMessage` (key, text, timestamp) | `internal/meta/manage.go` `Edit` |
| Unsend (plain) | LS | `DeleteMessageTask` (label 33) | the other side receives an `LSDeleteThenInsertMessage` with `IsUnsent` and `LSHandleRepliesOnUnsend` |
| Unsend (encrypted) | E2EE | `ConsumerApplication_ApplicationData_Revoke` | |
| Remove for me | LS | `DeleteMessageMeOnlyTask` (label 155) | encrypted chats: no call known |
| Mute | LS | `MuteThreadTask` (label 144): `mute_expire_time_ms` (-1 forever, 0 off) | confirmed by an `LSUpdateThreadMuteSetting` event; for an encrypted thread (sync group 1 or 95) the task completes and no event follows: msgr refuses |
| Delete a chat | LS | `DeleteThreadTask` (label 146), sync group 1 (95 for encrypted) | a group is left first (`RemoveParticipantTask` / whatsmeow `LeaveGroup`) |
| Disappearing timer | E2EE | `MessageApplication_Metadata.ChatEphemeralSetting` in an empty `SendFBMessage` | the receiver gets metadata with no content |
| Plain group | LS | `CreateGroupTask` (label 130): participants, a temporary thread id, `SendType 8` | answered by `LSReplaceOptimisticThread` (real thread key) |
| Group name | LS / E2EE | `RenameThreadTask` (32) / whatsmeow `SetGroupName` | |
| Group members | LS / E2EE | `AddParticipantsTask` (23), `RemoveParticipantTask` (140) / whatsmeow `UpdateGroupParticipants` add, remove | participants arrive as `LSAddParticipantIdToGroupThread` / `LSRemoveParticipantFromThread` rows (stored in `members`) |
| Group admin | LS / E2EE | `UpdateAdminTask` (25) / `UpdateGroupParticipants` promote, demote | |
| Group info | E2EE | whatsmeow `GetGroupInfo` | plain groups: the `members` table |
| People search | LS | `SearchUserTask` (30) | rows `LSInsertSearchResult`; `BlockedByViewerStatus` shows a block |
| Block / unblock | LS | `SetUserBlockStatusTask` (label 334) | confirmed by `LSResetUserBlockStatus` |
| Share location | E2EE | `ConsumerApplication_LocationMessage` (lat, lng, name) | the receiver stores kind `location`, body `lat,lng name` |
| Group picture, group description (encrypted groups) | E2EE | whatsmeow `SetGroupPhoto`, `SetGroupDescription` | tried live: HTTP 401 and 500, not offered |
