import test from 'node:test'
import assert from 'node:assert/strict'
import {
  artifactTarget,
  domainTarget,
  formatHash,
  parseHash,
  resolveNavigationTarget,
} from '../src/lib/router.ts'

const resolveStub = (raw) => {
  const valid = new Set(['overview', 'artifacts', 'topics', 'series', 'library', 'rules'])
  return valid.has(raw) ? raw : 'overview'
}

test('parseHash extracts tab and route-scoped params cleanly', () => {
  assert.deepEqual(parseHash('#artifacts&open=orca%3Aabc%201', resolveStub), {
    tab: 'artifacts',
    read: null,
    doc: null,
    open: 'orca:abc 1',
    domain: null,
  })

  assert.deepEqual(parseHash('#topics&domain=cloud-native', resolveStub), {
    tab: 'topics',
    read: null,
    doc: null,
    open: null,
    domain: 'cloud-native',
  })

  assert.deepEqual(parseHash('#series&doc=09-Interview%2Fguide.md&read=07-Projects%2Fp.md', resolveStub), {
    tab: 'series',
    read: '07-Projects/p.md',
    doc: '09-Interview/guide.md',
    open: null,
    domain: null,
  })

  // Leading read= with no tab falls back to default tab while keeping read path
  assert.deepEqual(parseHash('#read=03-Debug%2Fbug.md', resolveStub), {
    tab: 'overview',
    read: '03-Debug/bug.md',
    doc: null,
    open: null,
    domain: null,
  })
})

test('parseHash ignores mismatched params and handles malformed percent-encoding', () => {
  assert.deepEqual(parseHash('#library&open=should-drop&domain=also-drop&doc=nope', resolveStub), {
    tab: 'library',
    read: null,
    doc: null,
    open: null,
    domain: null,
  })

  const badPct = parseHash('#artifacts&open=%E0%A4%A', resolveStub)
  assert.equal(badPct.tab, 'artifacts')
  assert.equal(badPct.open, '%E0%A4%A')
})

test('formatHash round-trips all deep-link params without clobbering open or domain', () => {
  const cases = [
    '#overview',
    '#artifacts&open=orca%3A42',
    '#topics&domain=golang',
    '#series&doc=09-Interview%2F01.md',
    '#artifacts&open=local%3Apage&read=07-Projects%2Fkg.md',
  ]
  for (const hash of cases) {
    const parsed = parseHash(hash, resolveStub)
    assert.equal(formatHash(parsed), hash)
  }
})

test('resolveNavigationTarget updates open param even when already on #artifacts', () => {
  const current = parseHash('#artifacts&open=first-id', resolveStub)
  const next = resolveNavigationTarget(current, artifactTarget('second-id'), resolveStub)
  assert.equal(next.tab, 'artifacts')
  assert.equal(next.open, 'second-id')
  assert.equal(formatHash(next), '#artifacts&open=second-id')

  const toDomain = resolveNavigationTarget(next, domainTarget('kubernetes'), resolveStub)
  assert.equal(toDomain.tab, 'topics')
  assert.equal(toDomain.domain, 'kubernetes')
  assert.equal(toDomain.open, null)
  assert.equal(formatHash(toDomain), '#topics&domain=kubernetes')
})
