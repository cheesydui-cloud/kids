// In-memory handoff for a node's one-time plaintext Token.
//
// Since v0.25.16 node secrets are stored only as hashes, the plaintext is
// available exactly once: in the create / reset API response. The create
// flow shows it in a modal on the list page and then navigates to the node
// detail page, whose install command needs the same value. This module
// carries it across that navigation in plain JS memory only — it is never
// written to localStorage / sessionStorage / the URL, and a page reload
// loses it (the operator must reset the token again, by design).
let pending = null

export function stashNodeSecret(nodeId, secret) {
  if (nodeId == null || !secret) return
  pending = { nodeId: String(nodeId), secret }
}

// Returns the stashed secret for nodeId exactly once, then forgets it.
// A stash for a different node (or none) yields ''.
export function takeNodeSecret(nodeId) {
  if (!pending || pending.nodeId !== String(nodeId)) return ''
  const { secret } = pending
  pending = null
  return secret
}
