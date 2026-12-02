// The worker of icebath.app. Every request is answered here, from the files the site's build wrote (env.ASSETS) or by a redirect to the
// release a package belongs to: the address alone gives a browser the page, a program that fetches it for a shell the install script,
// and PowerShell the PowerShell one. The table of every request and its answer is in _work/notes/item47/log.md

// The page, and the install scripts the address gives a terminal
const PAGE = '/index.html'
const SHELL = '/install.sh'
const POWERSHELL = '/install.ps1'

// Agents of Windows PowerShell (WindowsPowerShell/5.1) and PowerShell 7 (PowerShell/7.x), whose irm and iwr fetch the address
const POWERSHELL_AGENT = /PowerShell\//i
// Agents of programs that fetch an address for a shell rather than for a person: curl, wget (BusyBox's says Wget), the fetch of the BSDs,
// HTTPie, xh and aria2
const FETCHER_AGENT = /^(?:curl|wget|fetch|libfetch|httpie|xh|aria2)\b/i

// Packages the repositories list, each on the release of the version its own name carries: the path asked, then the version and the name
// of the release asset
const PACKAGES = [
  [/^\/apt\/pool\/(icebath_(\d+\.\d+\.\d+)_(?:amd64|arm64)\.deb)$/, (m) => [m[2], m[1]]],
  [/^\/rpm\/(icebath-(\d+\.\d+\.\d+)-\d+\.(?:x86_64|aarch64)\.rpm)$/, (m) => [m[2], m[1]]],
  [/^\/apk\/(x86_64|aarch64)\/icebath-(\d+\.\d+\.\d+)(?:-r\d+)?\.apk$/, (m) => [m[2], `icebath_${m[2]}_${m[1]}.apk`]],
]

// The skills index, kept as gzip because the host serves no file of its full size
const SKILLS_INDEX = '/api/skills-index.json'
const SKILLS_INDEX_GZIP = '/api/skills-index.json.gz'

// How long each kind of answer may be kept by a browser and the caches between
const CACHE = {
  // Answers that change with every release or depend on who asks
  fresh: 'no-cache',
  // Documents the program reads, the indexes of the repositories, the redirects to packages
  short: 'public, max-age=300',
  // Keys, the client metadata document, robots.txt, security.txt
  hour: 'public, max-age=3600',
  // Images
  day: 'public, max-age=86400',
  missing: 'public, max-age=60',
}

// Type of a file by its path, where the one the host gives by its ending is wrong or missing
const TYPES = [
  [/\.html$/, 'text/html; charset=utf-8'],
  [/\.json$/, 'application/json; charset=utf-8'],
  [/^\/keys\/.*\.gpg$/, 'application/pgp-keys'],
  [/\.(?:sh|ps1|cmd|asc|pub|repo|txt|gpg)$/, 'text/plain; charset=utf-8'],
  [/^\/apt\/dists\/.*\/(?:Release|InRelease|Packages)$/, 'text/plain; charset=utf-8'],
  [/\.xml$/, 'application/xml; charset=utf-8'],
  [/\.gz$/, 'application/gzip'],
  [/\.zst$/, 'application/zstd'],
]

// Paths whose documents any website may read: what the program and other programs fetch
const SHARED = /^\/(?:api|oauth|keys)\//

// Headers every answer carries
const EVERY = {
  'Strict-Transport-Security': 'max-age=31536000',
  'X-Content-Type-Options': 'nosniff',
  'Referrer-Policy': 'strict-origin-when-cross-origin',
}

export default {
  async fetch(request, env) {
    const url = new URL(request.url)
    if (url.protocol === 'http:') {
      url.protocol = 'https:'
      return redirect(url.href, 301, CACHE.hour)
    }
    if (request.method === 'OPTIONS') return options(url.pathname)
    if (request.method !== 'GET' && request.method !== 'HEAD') return refused()
    const path = url.pathname
    if (path === '/') return home(request, env)
    if (path === PAGE) return redirect(new URL('/', url).href, 301, CACHE.hour)
    if (path === SKILLS_INDEX) return skillsIndex(request, env)
    if (path === '/.well-known/security.txt') return securityText(request)
    for (const [pattern, release] of PACKAGES) {
      const match = path.match(pattern)
      if (match) {
        const [version, asset] = release(match)
        return redirect(`${env.RELEASES}/v${version}/${asset}`, 302, CACHE.short)
      }
    }
    return file(request, env, path)
  },
}

// The address alone: the PowerShell script to PowerShell, the shell script to a program that fetches it for a shell or names no agent at
// all, the page to anything that asks for HTML and to every browser
async function home(request, env) {
  const agent = request.headers.get('user-agent') || ''
  const accept = request.headers.get('accept') || ''
  if (POWERSHELL_AGENT.test(agent)) return script(request, env, POWERSHELL)
  if (!/text\/html/i.test(accept) && (agent.trim() === '' || FETCHER_AGENT.test(agent))) return script(request, env, SHELL)
  return page(request, env)
}

// An install script as the answer of the address, which depends on who asks
async function script(request, env, path) {
  const stored = await env.ASSETS.fetch(new URL(path, request.url))
  if (!stored.ok) return missing(request, path)
  const headers = answer(path, CACHE.fresh)
  headers.set('Vary', 'User-Agent, Accept')
  return new Response(request.method === 'HEAD' ? null : stored.body, { status: 200, headers })
}

// The page, its inline style and script allowed by a nonce made for this answer alone, the release it was built from written in
async function page(request, env) {
  const stored = await env.ASSETS.fetch(new URL(PAGE, request.url))
  if (!stored.ok) return missing(request, PAGE)
  const nonce = btoa(String.fromCharCode(...crypto.getRandomValues(new Uint8Array(18))))
  const headers = answer(PAGE, CACHE.fresh)
  headers.set('Vary', 'User-Agent, Accept')
  headers.set(
    'Content-Security-Policy',
    `default-src 'none'; img-src 'self' data:; style-src 'nonce-${nonce}' https://fonts.googleapis.com; ` +
      `font-src https://fonts.gstatic.com; script-src 'nonce-${nonce}'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'`,
  )
  headers.set('X-Frame-Options', 'DENY')
  headers.set('Cross-Origin-Opener-Policy', 'same-origin')
  headers.set('Permissions-Policy', 'camera=(), microphone=(), geolocation=(), payment=(), usb=()')
  if (request.method === 'HEAD') return new Response(null, { status: 200, headers })
  const version = env.VERSION ? `v${env.VERSION}` : ''
  const body = new HTMLRewriter()
    .on('script', { element: (e) => e.setAttribute('nonce', nonce) })
    .on('style', { element: (e) => e.setAttribute('nonce', nonce) })
    .on('[data-version]', { element: (e) => version && e.setInnerContent(version) })
    .on('a[data-release]', { element: (e) => version && e.setAttribute('href', `${env.REPOSITORY}/releases/tag/${version}`) })
    .transform(new Response(stored.body, { headers: { 'Content-Type': 'text/html; charset=utf-8' } }))
  return new Response(body.body, { status: 200, headers })
}

// The skills index, stored as gzip: given so to a client that takes gzip, decoded for one that does not
async function skillsIndex(request, env) {
  const stored = await env.ASSETS.fetch(new URL(SKILLS_INDEX_GZIP, request.url))
  if (!stored.ok) return missing(request, SKILLS_INDEX)
  const headers = answer(SKILLS_INDEX, CACHE.short)
  headers.set('Vary', 'Accept-Encoding')
  const gzip = takesGzip(request)
  if (gzip) {
    headers.set('Content-Encoding', 'gzip')
    const length = stored.headers.get('content-length')
    if (length) headers.set('Content-Length', length)
  }
  if (request.method === 'HEAD') return new Response(null, { status: 200, headers })
  if (gzip) return new Response(stored.body, { status: 200, headers, encodeBody: 'manual' })
  return new Response(stored.body.pipeThrough(new DecompressionStream('gzip')), { status: 200, headers })
}

// Whether the client takes gzip: it names gzip, or anything, without a weight of zero
function takesGzip(request) {
  return (request.headers.get('accept-encoding') || '').split(',').some((part) => {
    const [name, ...params] = part.trim().toLowerCase().split(';')
    const weight = params.map((p) => p.trim()).find((p) => p.startsWith('q='))
    return (name === 'gzip' || name === 'x-gzip' || name === '*') && (!weight || Number(weight.slice(2)) > 0)
  })
}

// Where to tell icebath of a security problem, RFC 9116; it stays good for half a year from each time it is read
function securityText(request) {
  const expires = new Date(Date.now() + 182 * 24 * 3600 * 1000).toISOString().replace(/\.\d+Z$/, 'Z')
  const text =
    'Contact: https://github.com/nickheyer/icebath/security/advisories/new\n' +
    `Expires: ${expires}\n` +
    'Preferred-Languages: en\n' +
    'Canonical: https://icebath.app/.well-known/security.txt\n'
  const headers = answer('/security.txt', CACHE.hour)
  return new Response(request.method === 'HEAD' ? null : text, { status: 200, headers })
}

// A file the build wrote, as the host answers for it (conditional and range requests included), with its type, how long it may be kept,
// and who may read it
async function file(request, env, path) {
  const stored = await env.ASSETS.fetch(request)
  if (stored.status === 404) return missing(request, path)
  const headers = answer(path, lifetime(path), stored.headers)
  return new Response(request.method === 'HEAD' ? null : stored.body, { status: stored.status, headers })
}

// How long a file may be kept, by what it is
function lifetime(path) {
  if (/\.(?:webp|png|ico)$/.test(path)) return CACHE.day
  if (/^\/(?:keys|oauth)\//.test(path) || path === '/robots.txt') return CACHE.hour
  if (/^\/install\.(?:sh|ps1|cmd)$/.test(path)) return CACHE.fresh
  return CACHE.short
}

// Headers of an answer of the path: those the host gave, its type, how long it may be kept, who may read it, and those every answer carries
function answer(path, cache, given) {
  const headers = new Headers(given)
  for (const [pattern, type] of TYPES) {
    if (pattern.test(path)) {
      headers.set('Content-Type', type)
      break
    }
  }
  headers.set('Cache-Control', cache)
  if (SHARED.test(path)) headers.set('Access-Control-Allow-Origin', '*')
  for (const [name, value] of Object.entries(EVERY)) headers.set(name, value)
  return headers
}

// The methods an address answers, and for the documents programs read what other websites may ask of them
function options(path) {
  const headers = new Headers({ Allow: 'GET, HEAD, OPTIONS', ...EVERY })
  if (SHARED.test(path)) {
    headers.set('Access-Control-Allow-Origin', '*')
    headers.set('Access-Control-Allow-Methods', 'GET, HEAD')
    headers.set('Access-Control-Max-Age', '86400')
  }
  return new Response(null, { status: 204, headers })
}

// A method the site does not answer
function refused() {
  const headers = new Headers({ Allow: 'GET, HEAD, OPTIONS', 'Content-Type': 'text/plain; charset=utf-8', 'Cache-Control': 'no-store', ...EVERY })
  return new Response('icebath.app answers GET and HEAD only.\n', { status: 405, headers })
}

// A redirect, which a CIMD fetcher never meets: nothing the program reads is answered with one
function redirect(target, status, cache) {
  return new Response(null, { status, headers: { Location: target, 'Cache-Control': cache, ...EVERY } })
}

// Nothing at the path: a short page for a browser, a line for anything else
function missing(request, path) {
  const html = /text\/html/i.test(request.headers.get('accept') || '')
  const headers = new Headers({ 'Cache-Control': CACHE.missing, Vary: 'Accept', ...EVERY })
  let body
  if (html) {
    headers.set('Content-Type', 'text/html; charset=utf-8')
    headers.set('Content-Security-Policy', "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
    body =
      '<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">' +
      '<title>Not found · icebath</title><p>Nothing is at this address. The page of icebath is at <a href="/">icebath.app</a>.</p></html>\n'
  } else {
    headers.set('Content-Type', 'text/plain; charset=utf-8')
    body = `Nothing is at ${path} on icebath.app.\n`
  }
  return new Response(request.method === 'HEAD' ? null : body, { status: 404, headers })
}
