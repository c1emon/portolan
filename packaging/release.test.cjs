const { test } = require('node:test')
const assert = require('node:assert/strict')
const { createHash } = require('node:crypto')
const { mkdtempSync, rmSync, writeFileSync } = require('node:fs')
const { tmpdir } = require('node:os')
const publish = require('./release.cjs')

function fixture(t) {
  const dir = mkdtempSync(tmpdir() + '/portolan-')
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const names = ['a.deb', 'b.deb', 'c.pkg', 'a.tar.gz', 'b.tar.gz']
  writeFileSync(dir + '/SHA256SUMS', names.map(name => {
    writeFileSync(dir + '/' + name, name)
    return createHash('sha256').update(name).digest('hex') + '  ' + name + '\n'
  }).join(''))

  const context = { ref: 'refs/tags/v0.5.0', sha: 'abc' }
  const releases = [], assets = [], writes = []
  let id = 0
  const repos = {
    listReleases: () => releases,
    listReleaseAssets: () => assets.slice(),
    createRelease(params) {
      writes.push('create')
      const data = { ...params, id: ++id, author: { login: 'github-actions[bot]' } }
      releases.push(data)
      return { data }
    },
    uploadReleaseAsset({ name, data, headers }) {
      assert.equal(headers?.['content-type'], 'application/octet-stream')
      assert.ok(Buffer.isBuffer(data))
      if (state.interrupt === name) throw new Error('interrupted')
      writes.push(name)
      assets.push({ name, data, id: ++id, state: 'uploaded', uploader: { login: 'github-actions[bot]' } })
    },
    deleteReleaseAsset({ asset_id }) {
      writes.push('delete')
      assets.splice(assets.findIndex(a => a.id === asset_id), 1)
    },
    getReleaseAsset({ asset_id }) {
      return assets.find(a => a.id === asset_id)
    },
    updateRelease({ draft }) {
      writes.push('publish')
      releases[0].draft = draft
    },
  }
  const git = {
    getRef: () => ({ data: { object: { type: 'tag', sha: 'annotated' } } }),
    getTag: () => ({ data: { object: { type: 'commit', sha: state.commit } } }),
  }
  const github = { rest: { repos, git }, paginate: fn => fn() }
  const state = {
    repos, writes, releases, assets, context, commit: context.sha,
    delays: [],
    run: () => publish(github, context, dir, ms => state.delays.push(ms)),
    async interruptUpload() {
      state.interrupt = 'c.pkg'
      await assert.rejects(state.run(), /interrupted/)
      assert.equal(releases[0].draft, true)
      writes.length = 0
      state.interrupt = null
    },
  }
  return state
}

test('wait for a newly created draft without repeating any writes', async t => {
  const f = fixture(t)
  f.repos.listReleases = () => {
    if (f.delays.length === 4) return f.releases
    assert.ok(f.writes.length <= 1)
    return []
  }
  await f.run()
  assert.deepEqual(f.delays, [1000, 2000, 4000, 8000])
  assert.deepEqual(f.writes, ['create', 'a.deb', 'b.deb', 'c.pkg', 'a.tar.gz', 'b.tar.gz', 'SHA256SUMS', 'publish'])
})

test('leave an invisible draft untouched when retries run out', async t => {
  const f = fixture(t)
  f.repos.listReleases = () => []
  await assert.rejects(f.run(), /still missing/)
  assert.deepEqual(f.delays, [1000, 2000, 4000, 8000])
  assert.deepEqual(f.writes, ['create'])
})

for (const [problem, mutate] of Object.entries({
  moved: f => { f.commit = 'other' },
  replaced: f => { f.releases[0].id++ },
  published: f => { f.releases[0].draft = false },
  foreign: f => { f.releases[0].author.login = 'someone' },
  duplicate: f => f.releases.push({ ...f.releases[0], id: 42 }),
})) {
  test('stop immediately during visibility retry on ' + problem, async t => {
    const f = fixture(t)
    f.repos.listReleases = () => {
      if (!f.delays.length) return []
      mutate(f)
      return problem === 'moved' ? [] : f.releases
    }
    await assert.rejects(f.run(), /moved|unowned/)
    assert.deepEqual(f.delays, [1000])
    assert.deepEqual(f.writes, ['create'])
  })
}

test('never retry disappearance after a draft was visible', async t => {
  const f = fixture(t)
  f.repos.listReleases = () => f.assets.length ? [] : f.releases
  await assert.rejects(f.run(), /Missing/)
  assert.deepEqual(f.delays, [])
  assert.deepEqual(f.writes, ['create', 'a.deb'])
})

test('resume an interrupted draft and protect the public result', async t => {
  const f = fixture(t)
  await f.interruptUpload()
  f.assets[1].data = Buffer.from('old build')
  await f.run()
  assert.deepEqual(f.writes, ['delete', 'b.deb', 'c.pkg', 'a.tar.gz', 'b.tar.gz', 'SHA256SUMS', 'publish'])
  assert.match(f.releases[0].body, /FreeBSD 15\.1 amd64 .*FreeBSD:15:amd64.*26\.7\.11/)
  f.writes.length = 0
  await assert.rejects(f.run(), /public/)
  assert.deepEqual(f.writes, [])
})

for (const [problem, mutate] of Object.entries({
  author: f => { f.releases[0].author.login = 'someone' },
  marker: f => { f.releases[0].body = 'foreign workflow' },
  duplicate: f => f.releases.push({ ...f.releases[0], id: 42 }),
  moved: f => { f.commit = 'new' },
  commit: f => { f.context.sha = f.commit = 'new' },
  uploader: f => { f.assets[0].uploader.login = 'someone' },
  unexpected: f => f.assets.push({ name: 'unexpected', id: 100 }),
  prerelease: f => { f.context.ref += '-rc1' },
})) {
  test('stop before mutation on ' + problem, async t => {
    const f = fixture(t)
    await f.interruptUpload()
    mutate(f)
    await assert.rejects(f.run(), /unowned|moved|Unexpected|Expected a release tag/)
    assert.deepEqual(f.writes, [])
  })
}

for (const [problem, mutate] of Object.entries({
  missing: f => f.assets.shift(),
  package: f => { f.assets[0].data = Buffer.from('wrong') },
  manifest: f => { f.assets.at(-1).data = Buffer.from('wrong') },
  moved: f => { f.commit = 'other' },
  published: f => { f.releases[0].draft = false },
})) {
  test('stop after upload on ' + problem, async t => {
    const f = fixture(t)
    const upload = f.repos.uploadReleaseAsset
    f.repos.uploadReleaseAsset = params => {
      upload(params)
      if (params.name === 'SHA256SUMS') mutate(f)
    }
    await assert.rejects(f.run(), /Missing|moved/)
    assert.equal(f.writes.includes('publish'), false)
  })
}
