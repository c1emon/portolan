const { readFileSync } = require('node:fs')
const { createHash } = require('node:crypto')
const { setTimeout: sleep } = require('node:timers/promises')

module.exports = async function publish(github, { repo, ref, sha }, dir, wait = sleep) {
  const { repos, git } = github.rest
  if (!/^refs\/tags\/v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.test(ref)) {
    throw new Error('Expected a release tag')
  }
  const tag = ref.slice('refs/tags/'.length)
  const body = [
    'FreeBSD 15.1 amd64 (FreeBSD:15:amd64), targeting the OPNsense CE 26.7.11 baseline.',
    'Installation tested on FreeBSD only, not on OPNsense.',
    '',
    `<!-- .github/workflows/packages.yml ${sha} -->`,
  ].join('\n')

  const manifest = readFileSync(`${dir}/SHA256SUMS`)
  const hashes = new Map()
  for (const line of manifest.toString().trimEnd().split('\n')) {
    const match = /^([a-f0-9]{64})  ([\w.-]+)$/.exec(line)
    if (!match) throw new Error('Invalid SHA256SUMS')
    hashes.set(match[2], match[1])
  }
  if (hashes.size !== 5 || hashes.has('SHA256SUMS')) throw new Error('Expected five packages')
  const names = [...hashes.keys(), 'SHA256SUMS']

  async function checkTag() {
    let { data: { object } } = await git.getRef({ ...repo, ref: ref.slice(5) })
    while (object.type === 'tag') {
      const { data } = await git.getTag({ ...repo, tag_sha: object.sha })
      object = data.object
    }
    if (object.type !== 'commit' || object.sha !== sha) throw new Error('Release tag moved')
  }

  async function listDraftCandidates() {
    const all = await github.paginate(repos.listReleases, { ...repo, per_page: 100 })
    await checkTag()
    return all.filter(r => r.tag_name === tag)
  }

  // Only the first list lookup after our own create may lag behind the write.
  let awaitingVisibility = false
  async function draft(expectedID) {
    let matches = await listDraftCandidates()
    if (expectedID && awaitingVisibility) {
      for (const delay of [1000, 2000, 4000, 8000]) {
        if (matches.length) break
        await wait(delay)
        matches = await listDraftCandidates()
      }
      if (!matches.length) throw new Error('New draft still missing after visibility retries')
      awaitingVisibility = false
    }
    if (!matches.length && !expectedID) {
      const { data } = await repos.createRelease({
        ...repo, tag_name: tag, target_commitish: sha, draft: true, name: tag, body,
      })
      matches.push(data)
      awaitingVisibility = true
    }
    const [r] = matches
    if (matches.length !== 1 || !r.id || (expectedID && r.id !== expectedID) ||
        r.draft !== true || r.author?.login !== 'github-actions[bot]' ||
        r.body?.replaceAll('\r\n', '\n') !== body || r.tag_name !== tag) {
      throw new Error('Missing, public, ambiguous or unowned release')
    }
    return r.id
  }

  const release_id = await draft()
  const target = { ...repo, release_id }
  async function assets() {
    const list = await github.paginate(repos.listReleaseAssets, { ...target, per_page: 100 })
    const map = new Map(list.map(a => [a.name, a]))
    if (map.size !== list.length || list.some(a =>
      !names.includes(a.name) || !a.id || a.uploader?.login !== 'github-actions[bot]')) {
      throw new Error('Unexpected release assets')
    }
    return map
  }

  async function matches(asset) {
    if (asset?.state !== 'uploaded') return false
    const { data } = await repos.getReleaseAsset({
      ...repo, asset_id: asset.id, headers: { accept: 'application/octet-stream' },
    })
    const bytes = Buffer.from(data)
    if (asset.name === 'SHA256SUMS') return manifest.equals(bytes)
    return createHash('sha256').update(bytes).digest('hex') === hashes.get(asset.name)
  }

  const existing = await assets()
  for (const name of names) {
    const asset = existing.get(name)
    if (await matches(asset)) continue
    const data = readFileSync(`${dir}/${name}`)
    await draft(release_id)
    if (asset) {
      await repos.deleteReleaseAsset({ ...repo, asset_id: asset.id })
      await draft(release_id)
    }
    await repos.uploadReleaseAsset({
      ...target, name, data, headers: { 'content-type': 'application/octet-stream' },
    })
  }

  const uploaded = await assets()
  for (const name of names) {
    if (!await matches(uploaded.get(name))) throw new Error(`Missing or corrupt asset: ${name}`)
  }
  const latest = await assets()
  if (names.some(name => latest.get(name)?.id !== uploaded.get(name).id)) {
    throw new Error('Assets changed during verification')
  }
  await draft(release_id)
  await repos.updateRelease({ ...target, draft: false })
}
