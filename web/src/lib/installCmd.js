export const PO0_BANNED_PORTS = new Set([80, 443, 8080, 8443, 8000, 1080])

// parsePo0Proxy accepts only http://host:port. Socks cannot keep the agent online.
export function parsePo0Proxy(raw) {
  const s = (raw || '').trim()
  if (!s) return { ok: false, reason: 'empty' }
  let u
  try { u = new URL(s) } catch { return { ok: false, reason: 'bad' } }
  if (u.protocol !== 'http:') return { ok: false, reason: 'scheme' }
  if (u.username || u.password || u.search || u.hash) return { ok: false, reason: 'bad' }
  if (u.pathname !== '/' && u.pathname !== '') return { ok: false, reason: 'bad' }
  const host = u.hostname
  if (!host || host.includes(':') || !/^[A-Za-z0-9._-]+$/.test(host)) {
    return { ok: false, reason: 'bad' }
  }
  // http://host and http://host:80 both omit the port in the URL parser.
  const port = u.port ? Number(u.port) : 80
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    return { ok: false, reason: 'bad' }
  }
  if (PO0_BANNED_PORTS.has(port)) return { ok: false, reason: 'banned' }
  return { ok: true, proxy: `http://${host}:${port}`, host, port }
}

export function po0ProxyError(reason) {
  if (reason === 'empty') return '出口机命令跑完后，把打印的「出口代理: http://...」填到这里，才会出现 Po0 命令'
  if (reason === 'banned') return '这个端口在 Po0 上被封。请改用其它端口，例如 18443'
  if (reason === 'scheme') return '只接受 http://主机:端口。socks 不能让 agent 长期连上面板'
  return '代理地址要写成 http://出口地址:18443'
}

export function shq(s) {
  return `'${String(s).replace(/'/g, `'\\''`)}'`
}

// po0ExitCommand is pasted on the exit machine. It only downloads a script and
// runs that file with bash. The pasted text has no exit, so a failure cannot
// log out the SSH session.
export function po0ExitCommand(proxy, panelUrl) {
  const base = String(panelUrl || '').replace(/\/+$/, '')
  const parsed = parsePo0Proxy(proxy)
  const args = [`--panel-url ${shq(base)}`]
  if (parsed.ok) {
    args.push(`--listen ${shq(parsed.host)}`, `--port ${parsed.port}`)
  }
  return `curl -fsSL --max-time 60 -o /tmp/kids-po0-exit.sh ${shq(base + '/v1/po0-exit')} && bash /tmp/kids-po0-exit.sh ${args.join(' ')}`
}

export function po0InstallCommand({ panelUrl, token, portRange, relayHost, relayHostV6, insecure, proxy }) {
  const parsed = parsePo0Proxy(proxy)
  if (!parsed.ok) throw new Error(parsed.reason)
  const base = String(panelUrl || '').replace(/\/+$/, '')
  const lines = [
    `curl -fsSL --max-time 60 -x ${shq(parsed.proxy)} \\`,
    `  -o /tmp/install-agent.sh \\`,
    `  ${shq(base + '/v1/install-agent')}`,
    `bash /tmp/install-agent.sh \\`,
    `  --panel-url ${shq(base)} \\`,
    `  --token ${shq(token)} \\`,
    `  --port-range ${shq(portRange || '10001-60000')} \\`,
  ]
  if (relayHost) lines.push(`  --relay-host ${shq(relayHost)} \\`)
  if (relayHostV6) lines.push(`  --relay-host-v6 ${shq(relayHostV6)} \\`)
  if (insecure) lines.push(`  --insecure \\`)
  lines.push(`  --proxy ${shq(parsed.proxy)}`)
  return lines.join('\n')
}
