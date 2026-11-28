# api-recon — Reference manual

Grep recipes, `config.json` templates, and troubleshooting. All grep runs against the `js/` directory. When a bundle is a single line, you can first run `js-beautify` or `sed 's/}/}\n/g'`; usually a raw grep with a context window is enough.

## Script notes

All files in `scripts/` are **reference templates**; adjust them for the target site before running. Typical places to change:

| Script | Commonly adjusted items |
|---|---|
| `harvest_static.py` | endpoint regex, webpack/Vite manifest parsing, micro-frontend publicPath, retries/concurrency |
| `runtime_harvest.js` | neutralize field names and success value, stub match rules and body structure, routes source, WS recording, `waitUntil`/`routeTimeout`/`proxy` |
| `preload.js` | `loginPathRe`, L1 stubs, `neutralize.fields`, `apiPattern`, whether to enable L3, `recordDetail`, `observe.*`, `neutralizeVueRouter` |
| `spider_mpa.py` | `--exclude` destructive links, cookie, depth/max, same-domain filter |
| `extract_route_map.py` | `routeMap` / `routeLink` regexes, KEY naming patterns |
| `build_perm_tree.py` | `userRouteAuth` parsing, `ROOTS`/`PREFIX_PARENT` hierarchy heuristics, stub outer field names |
| `config.json` | the unified entry point for all of the above site-specific parameters |

Place the adjusted files in the task working directory (e.g. `recon/`), and note in the report the specific changes relative to the reference scripts.

---

## A. The three gates of reverse engineering

### A1. The render gate — "How do I tell it thinks I'm logged in?"

```bash
grep -rhoaE '.{0,40}(isLogin|isAuthenticated|loggedIn|hasLogin|requireAuth)\b.{0,80}' js | head
grep -rhoaE 'function (getUser|getToken|getAuth)[0-9]?\([^)]*\)\{.{0,200}' js | head
grep -rhoaE '(localStorage|sessionStorage)\.getItem\("[^"]+"\)' js | sort -u
grep -rhoaE '(Cookies?|cookie)\.(get|load)\("[^"]+"\)' js | sort -u
grep -rhoaE '\batob\(|JSON\.parse\(|jwt|decode' js | head
```

Find the chain `isLogin = f(getUser())` → `getUser = decode(storage.read(KEY))`, and determine the **storage key**, the **container** (Cookie vs localStorage), and the **encoding**:

| Encoding | How to forge it in config |
|---|---|
| Plain string / `"1"` / token | `"value": "anything-truthy"` |
| `JSON.parse(x)` | `"value": "json:{\"id\":1,\"username\":\"admin\"}"` |
| `JSON.parse(atob(x))` | `"value": "b64json:{\"id\":1,\"username\":\"admin\"}"` |
| JWT | An unsigned / `alg:none` JWT, or signed with a key found in the bundle |
| Encrypted (SM2/AES/RSA) | Find a hardcoded key; forgeable when the render gate only needs a decodable blob; otherwise fall back to static |

→ Write into `cookies` / `localStorage`.

### A2. The interceptor gate — "What triggers the redirect to /login?"

```bash
grep -rhoaE '.{0,60}(interceptors\.response|axios|request\.use).{0,120}' js | head
grep -rhoaE '.{0,40}(response_code|errcode|errno|\bcode\b|\bret\b|\bstatus\b)\s*[=!]==?\s*[\-0-9]{1,4}.{0,60}' js | head -20
grep -rhoaE '.{0,40}(未登录|请重新登录|登录已过期|unauthorized|登录失效|授权|token.{0,10}invalid).{0,40}' js | head
grep -rhoaE '.{0,30}(location\.href|router\.(push|replace)|navigate)\([^)]*login[^)]*\)' js | head
```

Determine: the **field name**, the **success value** (usually `0` or `200`), and the **failure value that triggers the redirect**. Verify with a junk session:

```bash
curl -sk -X POST -H 'Cookie: <fakekey>=junk' https://target/api/<protected> -d '{}' -H 'Content-Type: application/json'
```

→ Write into `neutralize.fields` + `neutralize.success`.

### A3. The content gate — "Where do the menu / permissions come from?"

```bash
grep -rhoaE '"/api[^"]*(permission|perm|role|menu|acl|resource|nav)[^"]*"' js | sort -u
grep -rhoaE '.{0,30}(menus|permissions|menuList|routeList|authList|role_permissions)\b.{0,120}' js | head
grep -rhoaE 'userRouteAuth|getResultTree|routeMap|routeLink|hasPermission|checkAuth' js | head
grep -rhoaE '([A-Z_][A-Z0-9_]*):\{name:"[^"]*",link:"/[^"]+"\}' js | head
```

**Two layers of data** (common enterprise backend):

| API | Typical payload | Consumer |
|---|---|---|
| `.../role_permissions` | `{ permissions: string[], role_type }` | Route guards, button-level ACL |
| `.../permissions/all` | `tree[{ code, position, children }]` | Sidebar menu rendering |
| `userRouteAuth` in the bundle | `{ CODE: { url, name? } }` | code → frontend path |
| `routeMap` in the bundle | `{ KEY: { name, link } }` | Alias resolution (webpack `o.DASHBOARD`) |

Read the consumer code to confirm: how `getResultTree(tree, permissions)` filters, and which field `v-if` / `hasAuth(code)` checks.

**Manual forge** (small sites): build a permissive payload → `stubs`.

**Full permission-tree reconstruction** (large sites, sidebar/submodules still blank): see **Section I**.

---

## B. config.json template

```json
{
  "baseUrl": "https://target/",
  "runtimeMode": "both",
  "chromium": "/usr/bin/chromium",

  "cookies": [
    { "name": "auth", "value": "b64json:{\"id\":1,\"username\":\"admin\",\"role\":\"admin\",\"func\":{},\"permissions\":[\"*\"]}" }
  ],
  "localStorage": { "token": "faketoken", "isLogin": "1" },

  "neutralize": {
    "fields": ["response_code", "code", "errno", "ret", "status"],
    "success": 0,
    "flags": { "success": true, "message": "ok" }
  },
  "forward": true,
  "loginUrlPattern": "/login",
  "apiPattern": "/api/|/rest/|/graphql",

  "mockTier": "L1+L2",
  "recordDetail": true,
  "observe": {
    "storageReads": false,
    "cookieReads": false,
    "xhrHeaders": true
  },
  "neutralizeVueRouter": true,
  "stubs": [
    {
      "match": "permissions/all|/menu|role_permissions",
      "body": {
        "response_code": 0, "code": 0,
        "data": {
          "permissions": ["*"],
          "menus": [
            { "name": "dashboard", "path": "/dashboard", "show": true, "children": [] },
            { "name": "alert", "path": "/alert", "show": true, "children": [] }
          ]
        }
      }
    }
  ],

  "explore": {
    "clickTabs": true,
    "clickTables": true,
    "pushStateFallback": true,
    "maxMenuItems": 50
  },

  "routes": ["/dashboard", "/alert", "/asset", "/device", "/report", "/config", "/system"],
  "waitMs": 1500, "perRouteMs": 900, "headless": true,
  "waitUntil": "domcontentloaded",
  "routeTimeout": 12000,
  "proxy": "",

  "captureResponses": true, "recordWs": true, "respMax": 600
}
```

Field notes:
- `runtimeMode`: `depth` (Puppeteer), `coverage` (browser MCP), `both`
- `cookies[].value` prefixes: `b64json:` → base64(JSON); `json:` → raw JSON; no prefix → literal
- `forward: true` forwards real requests and rewrites the code field; `false` is a fully offline stub
- `mockTier`: the preload tiers enabled in coverage mode, e.g. `L1+L2`, `L1+L2+L3`
- `routes` come from `routes.txt`; after forging the menu the harness auto-appends `<a href>`
- `captureResponses` / `recordWs` are only effective in depth mode
- `waitUntil`: use `domcontentloaded` for large SPAs to avoid `networkidle2` hanging
- `routeTimeout`: the `page.goto` timeout for a single route (milliseconds)
- `proxy`: Puppeteer's `--proxy-server`; you can also set `HTTP_PROXY` / `HTTPS_PROXY`

### B1. Dual-stub template (role_permissions + permissions/all)

```json
"stubs": [
  {
    "match": "role_permissions",
    "body": {
      "response_code": 0,
      "data": {
        "permissions": ["MONITOR", "MONITOR_ALERT", "THREAT", "ASSETS_RISK"],
        "role_type": "SUPER_ADMIN"
      }
    }
  },
  {
    "match": "permissions/all",
    "body": {
      "response_code": 0,
      "data": [
        {
          "code": "MONITOR",
          "position": 1,
          "children": [
            { "code": "MONITOR_ALERT", "position": 1, "children": [] }
          ]
        }
      ]
    }
  }
]
```

The outer field names (`response_code` / `code` / `data`) must match the A2 interceptor gate; `permissions` must cover every leaf code in the tree.

---

## C. Coverage mode: preload config

Edit the `CONFIG` object at the top of `scripts/preload.js`, or replace it before CDP injection:

```javascript
const CONFIG = {
  loginPathRe: /\/(login|signin)(\/|$|\?)/i,
  mockTier: 'L1+L2',
  forward: true,
  recordDetail: true,
  extractUrlsFromResponse: true,
  neutralizeVueRouter: true,
  observe: { storageReads: false, cookieReads: false, xhrHeaders: true },
  neutralize: { fields: ['response_code', 'code'], success: 0 },
  stubs: [ /* same as config.json stubs */ ],
  apiPattern: /\/(api|apis|v\d+|dev|internal|graphql)\//i,
};
```

Verify: `window.__API_RECON_PRELOAD__ === true` and a stable pathname.

Export the recorded results:

```javascript
JSON.stringify({
  apis: [...window.__API_RECON_LOG__],
  detail: window.__API_RECON_DETAIL__,
  routes: [...(window.__API_RECON_ROUTES__ || [])],
  observe: window.__API_RECON_OBSERVE__,
}, null, 2)
```

---

## D. preload / runtime Hook capabilities

The browser Hook capabilities built into preload (coverage) and runtime_harvest (depth), and their coverage:

| Hook capability | Value for API discovery | Coverage |
|---|---|---|
| Hook fetch / XHR.open | Record request URL/method | ✅ `recordDetail` + `__API_RECON_LOG__` |
| Hook XHR.setRequestHeader | Discover headers such as Authorization | ✅ `observe.xhrHeaders` |
| Hook localStorage/cookie reads | Confirm session key names | ⚠️ optional `observe.storageReads/cookieReads` |
| Vue route retrieval | Fill in frontendRoutes | ✅ `__API_RECON_ROUTES__` (loaded routes) |
| Vue route-guard neutralization / login-redirect blocking | Open up modules to trigger APIs | ✅ `neutralizeVueRouter` + native redirect neutralization |
| React route retrieval | Fill in routes | ⚠️ static + clicks; no dedicated Hook |
| Page-redirect blocking (login path) | Stay on the page to analyze | ⚠️ only blocks the login path, to avoid blocking business navigation |
| Hook crypto libs (CryptoJS/SM, etc.) | Encrypted params → plaintext API body | ❌ must manually Hook the crypto function's input args; record the conclusion in config |
| Anti-debug bypass | Otherwise the runtime records no API | ❌ must handle manually; static still works |

---

## E. Endpoint extraction regexes (when static yields too few)

Loosen `extract_endpoints` in `harvest_static.py`, or do it manually:

```bash
grep -rhoaE '"/[a-z][A-Za-z0-9_/\-]{3,}"' js | sort -u
grep -rhoaE '/api/[a-zA-Z0-9_./-]+' js | sort -u
```

---

## F. Troubleshooting

| Symptom | Cause → handling |
|---|---|
| Very few static APIs | endpoint dialect mismatch → loosen the regexes (Section D) |
| chunk count ≪ manifest | CSS-only or undeployed chunks; 404s already retried |
| runtime still shows the login page | render gate wrong → recheck A1: key name, container, encoding, domain |
| Gets into the shell but modules are blank | content gate → forge the menu (A3); the `routes` path may be wrong |
| Each route only has bootstrap/locale | permission codes incomplete → Section I permission-tree reconstruction; check the `role_permissions` + `permissions/all` dual stub |
| Sidebar has entries but sub-pages are blank | tree is missing intermediate nodes, or codes don't match `userRouteAuth` |
| Every API redirects to login | interceptor gate → confirm `neutralize`; nested fields need the walk logic extended |
| WS frames are 0 | it only subscribes after user interaction; lengthen `perRouteMs` |
| Response body empty | only `forward: true` yields real responses |
| Chromium missing | install chromium or set `config.chromium` / `CHROMIUM` |
| Lots of mocks but still back to login | Hook too late or missing the `location.href` setter → document-start + preload |
| Lists all empty | L3 empty arrays are normal; keep clicking Tab/settings/details |
| Mistaking a Redux action for a route | filter internal paths containing get/set/change/clear/toggle/upload |
| Vue still redirects to login | preload is not document-start → change the injection timing; or when `neutralizeVueRouter: false`, clear the guards manually |
| Response has URLs but they didn't enter the log | enable `extractUrlsFromResponse`; or extract manually from `__API_RECON_DETAIL__` |
| Don't know the Authorization header name | enable `observe.xhrHeaders` or view the request headers in DevTools |
| runtime very slow / timeout | switch to `waitUntil: domcontentloaded`; lower `routeTimeout`; don't use `networkidle2` |
| Proxy connection failed | check `proxy` / environment variables; keep the Puppeteer and curl proxy ports consistent |

---

## G. Hardened targets

When the server validates the session step by step (a signed cookie that can't be forged, server-rendered menus that can't be stubbed), the runtime stalls at the shell. Expected behavior:

- **Static is enough for endpoint enumeration** — module paths are in the code
- If authorization permits, run the same harness with a **real session**: `forward: true`, no neutralize needed, capturing real methods/params/responses

---

## H. Per-task checklist

1. Confirm the authorization scope
2. **Read** `scripts/harvest_static.py` → adjust for the target → run → review `api_static.txt`, `routes.txt`
3. **Phase 1b**: path-anchor window expansion + binding layer → `param_candidates.json` (Section J)
4. Reverse-engineer A1/A2/A3 → write the site-specific `config.json`
5. **Read and adjust** `runtime_harvest.js` / `preload.js` before running
6. `runtimeMode=depth`: `npm install` → run the adjusted harvest script
7. `runtimeMode=coverage/both`: inject the adjusted preload at document-start → browser MCP dynamic enumeration + **parameter-trigger matrix**
8. Modules don't render → **Section I permission-tree reconstruction** → patch stubs → rerun
9. Parameter multi-sample diff + error back-inference → `params_merged.json`
10. Merge → `site_map.json` + `api_merged.txt`, honestly marking coverage, gaps, and where the scripts were changed

---

## I. Permission-tree reconstruction (Phase 4 deepening)

Use this when forging a simple `menus: [{ path, show: true }]` doesn't work and sub-modules still don't mount.

### I1. Locate the auth module

```bash
grep -l 'userRouteAuth' js/*.js
grep -l 'routeMap\|routeLink' js/*.js
grep -rhoaE 'getResultTree|role_permissions|permissions/all' js | head
```

Record: the **permission API path**, the **response field names**, and the **consuming chunk file name**.

### I2. Extract routeMap

```bash
python3 scripts/extract_route_map.py recon/js recon/
# produces recon/route_map.json
```

If `[!] no routeMap pattern found`: loosen the regexes in `extract_route_map.py`, or grep manually:

```bash
grep -rhoaE '([A-Z_][A-Z0-9_]*):\{name:"[^"]*",link:"/[^"]+"\}' js | head -20
```

### I3. Build the permission tree + stub

```bash
python3 scripts/build_perm_tree.py recon/js recon/ --config recon/config.json
```

Script logic:
1. Parse `userRouteAuth={MONITOR:{url:...},...}` (including webpack aliases `He=o.DASHBOARD`)
2. Use `route_map.json` to resolve alias → real path
3. Infer the parent from the code prefix (`MONITOR_ALERT` → `MONITOR`)
4. Output `permissions_tree.json`, `permissions_all_stub.json`, `role_permissions_stub.json`
5. With `--config`, automatically write into `config.json`'s `stubs` and extended `routes`

**Adjust for the target** (at the top of the script):
- `DEFAULT_ROOTS`: the list of top-level module codes
- `DEFAULT_PREFIX_PARENT`: the `PREFIX_` → parent mapping
- `DEFAULT_EXTRA_PARENT`: orphan nodes with non-prefix relationships

### I4. Verify stub consistency

```bash
# the permissions count should ≈ the userRouteAuth entry count
wc -l recon/perm_codes_all.txt
# routes should cover every link in route_map
python3 -c "import json; m=json.load(open('recon/route_map.json')); r=set(json.load(open('recon/config.json'))['routes']); print('missing', [v['link'] for v in m.values() if v['link'] not in r])"
```

### I5. Rerun the runtime and compare

```bash
node recon/runtime_harvest.js recon/config.json
# compare the runtime_api.json entry count before and after the forge; check whether /attack, /asset, etc. now show module APIs
```

| Before forging | After forging (success) |
|---|---|
| The same 3–5 bootstrap entries per route | Different routes trigger different module APIs |
| Only `/api/locale/language` | `/api/web/...` module endpoints appear |
| Single-digit routes in `routes.txt` | `routes` 80–110+ from route_map |

### I6. If it still fails

- **Coverage mode**: click the sidebar + Tabs — permission gating may only fetch after interaction
- **Stub fields**: compare the real API (curl + real session) with the stub's nesting
- **Extra guards**: grep for button-level checks like `hasPermission|checkRole|func.`, and extend `role_permissions.permissions`
- **Static fallback**: the module API paths are still in `api_static.txt`; the runtime only fills in METHOD/body; parameters keep `param_candidates.json` + recorded samples

---

## J. Parameter reverse engineering (Phase 1b / 5b / 5c)

**A methodology, not a general script.** Find paths with regexes; find parameters with anchor window expansion + UI binding chain + multi-sample diff + error back-inference.

### J1. Anchor window expansion — find the request-building object from a path

```bash
# anchor on a path already known from Phase 1
grep -n '"/api/user/list"' js/*.js
grep -rhoaE '.{0,120}("/api[^"]+").{0,200}' js | head
grep -rhoaE '(params|data|body|payload)\s*:\s*\{' js | head
grep -rhoaE '(get|post|put|delete|patch)\([^,]+,\s*\{' js | head
```

### J2. Wrapping layer and transport shape

```bash
# axios / unified request
grep -rhoaE '(axios|request)\.(get|post|put|delete|patch)\(' js | head
grep -rhoaE 'interceptors\.(request|response)' js | head

# GraphQL
grep -rhoaE '(query|mutation)\s+\w+|gql`|graphql\(' js | head
grep -rhoaE '\$[a-zA-Z_]+\s*:\s*(Int|String|Boolean|\[)' js | head

# FormData / multipart
grep -rhoaE 'FormData|\.append\(' js | head

# path parameters
grep -rhoaE 'path:\s*"/[^"]*:[^"]+"' js | head
grep -rhoaE 'useParams|route\.params|\$route\.params' js | head
```

### J3. Validation gate — required / format / enum

```bash
grep -rhoaE '(required|message|pattern|enum|validator)\s*:' js | head
grep -rhoaE 'yup\.|zod\.|async-validator|Form\.Item|a-form-item|el-form-item' js | head
grep -rhoaE 'rules\s*:\s*\[|name:\s*["\'][a-zA-Z_]+["\']' js | head
grep -rhoaE 'label.*value|options\s*:\s*\[' js | head
```

### J4. Binding layer — form → API

```bash
grep -rhoaE 'onFinish|handleSubmit|getFieldsValue|validateFields' js | head
grep -rhoaE '(pick|omit|transform|dayjs|moment)\(' js | head
```

runtime fill-in: DevTools → Network → request → **Initiator** (call stack), tracing the request-building function up from `fetch`/`send`.

### J5. Encrypted parameters

```bash
grep -rhoaE 'encrypt|decrypt|sign|CryptoJS|sm2|sm3|sm4|RSA|AES' js | head
```

**Don't guess fields on the ciphertext** — Hook the crypto function's **input args** and record the plaintext payload before encryption; write the conclusion into `config.json` / `param_candidates.json`.

### J6. Parameter-trigger matrix (mandatory in Phase 3)

For each module, record once per operation and diff the request body/query:

| Operation | Focus |
|---|---|
| List first screen | pagination defaults |
| Search | keyword, filters |
| Advanced filter | optional fields |
| Create/edit | the full entity |
| Batch/export | `ids[]`, `exportType` |
| Sort/paginate | `sortField`, `order` |

Produces `param_samples.json`: `[{ "path", "method", "action": "search", "body", "query", "headers" }]`

### J7. Confidence rules

| Confidence | Condition |
|---|---|
| **High** | static callsite + ≥2 consistent runtime samples |
| **Medium** | static only, or runtime only once |
| **Low** | inferred from a response/error, not secondarily verified |
| **Pending trigger** | a field known statically but not reached via UI/permissions |

### J8. Scenario quick-config

| Scenario | Order |
|---|---|
| REST list page | J1 request-building object → J6 four-way diff → J3 rules |
| Create/edit form | J3 Form name → J4 submit chain → runtime submit + deliberately leave a field blank to see the 400 |
| GraphQL | J2 variables declaration → runtime record variables per operation |
| Encrypted body | J5 Hook input args → the pre-encryption fields are the real params |

### J9. Mapping to api-recon phases

| api-recon | parameter recon |
|---|---|
| Phase 1 static | J1 anchor window expansion |
| Phase 2 A2 interceptor | globally injected fields (tenantId, sign) |
| Phase 3 runtime | J6 trigger matrix + `param_samples.json` |
| Phase 4 permission tree | different module forms differ → full fields only trigger once permissions suffice |
| Phase 5 merge | `params_merged.json` + confidence; don't fix requiredness from a single sample |

### J10. Troubleshooting

| Symptom | Handling |
|---|---|
| A field name exists statically but never appears in runtime | mark it "pending trigger"; complete the permission tree / click advanced filter / pick each option of a linked select |
| The same path with different body shapes | normal — record entries separately by `action`, don't force-merge into one schema |
| The stub response is fake but you want to see the params | **look at the outbound request's** body/headers; don't back-infer from the stub response |
| A 400 reports a nested field | mind the outer wrapper `data`/`bizData`/`variables` |
| GraphQL shows only the operation name | expand the `variables` JSON; find `$var: Type` statically |

---
