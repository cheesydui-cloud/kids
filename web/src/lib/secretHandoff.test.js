import test from 'node:test'
import assert from 'node:assert/strict'
import { stashNodeSecret, takeNodeSecret } from './secretHandoff.js'

test('take returns the stashed secret once, for the right node only', () => {
  stashNodeSecret(42, 'sekret')
  assert.equal(takeNodeSecret(43), '')
  assert.equal(takeNodeSecret('42'), 'sekret')
  assert.equal(takeNodeSecret(42), '')
})

test('empty secret or missing id stashes nothing', () => {
  stashNodeSecret(7, '')
  assert.equal(takeNodeSecret(7), '')
  stashNodeSecret(null, 'sekret')
  assert.equal(takeNodeSecret(7), '')
})
