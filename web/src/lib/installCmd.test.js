import test from 'node:test'
import assert from 'node:assert/strict'
import { parsePo0Proxy, po0ExitCommand, po0InstallCommand } from './installCmd.js'

test('po0 install curls through the exit proxy and does not pipe the panel', () => {
  const cmd = po0InstallCommand({
    panelUrl: 'https://dk.cnodelink.com',
    token: 'abc',
    portRange: '10001-60000',
    proxy: 'http://10.1.2.3:18443',
  })
  assert.match(cmd, /curl -fsSL --max-time 60 -x 'http:\/\/10\.1\.2\.3:18443'/)
  assert.match(cmd, /-o \/tmp\/install-agent\.sh/)
  assert.match(cmd, /bash \/tmp\/install-agent\.sh/)
  assert.match(cmd, /--proxy 'http:\/\/10\.1\.2\.3:18443'/)
  assert.match(cmd, /--token 'abc'/)
  assert.match(cmd, /--panel-url 'https:\/\/dk\.cnodelink\.com'/)
  assert.doesNotMatch(cmd, /install-agent \| bash/)
  assert.doesNotMatch(cmd, /gh-proxy/)
})

test('po0 proxy rejects banned ports and socks', () => {
  assert.equal(parsePo0Proxy('http://10.1.2.3:443').reason, 'banned')
  assert.equal(parsePo0Proxy('http://10.1.2.3:80').reason, 'banned')
  assert.equal(parsePo0Proxy('socks5://10.1.2.3:18443').reason, 'scheme')
  assert.equal(parsePo0Proxy('').reason, 'empty')
  assert.equal(parsePo0Proxy('http://10.1.2.3:18443').ok, true)
  assert.equal(parsePo0Proxy('http://177.5.54.5:18443').ok, true)
})

test('exit command downloads a script and does not exit the login shell', () => {
  const cmd = po0ExitCommand('http://10.8.0.4:18443/', 'https://dk.cnodelink.com/')
  assert.match(cmd, /^curl -fsSL --max-time 60 -o \/tmp\/kids-po0-exit\.sh 'https:\/\/dk\.cnodelink\.com\/v1\/po0-exit' && bash \/tmp\/kids-po0-exit\.sh /)
  assert.match(cmd, /--listen '10\.8\.0\.4'/)
  assert.match(cmd, /--port 18443/)
  assert.match(cmd, /--panel-url 'https:\/\/dk\.cnodelink\.com'/)
  assert.doesNotMatch(cmd, /(^|\n|;|&&|\|\|)\s*exit\b/)
  assert.doesNotMatch(cmd, /logout/)
  assert.doesNotMatch(cmd, /\| bash/)
  assert.doesNotMatch(cmd, /apt-get/)
})

test('empty proxy still emits an exit command that cannot log out ssh', () => {
  const cmd = po0ExitCommand('', 'https://dk.cnodelink.com')
  assert.match(cmd, /\/v1\/po0-exit/)
  assert.match(cmd, /&& bash \/tmp\/kids-po0-exit\.sh /)
  assert.match(cmd, /--panel-url 'https:\/\/dk\.cnodelink\.com'/)
  assert.doesNotMatch(cmd, /--listen /)
  assert.doesNotMatch(cmd, /(^|\n|;|&&|\|\|)\s*exit\b/)
  assert.doesNotMatch(cmd, /logout/)
})
