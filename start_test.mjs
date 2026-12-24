// Starts a built package like the VOICEVOX editor: the command from the manifest, without ".exe", in its own folder.
import { spawn } from 'node:child_process'
import { readFileSync } from 'node:fs'
import path from 'node:path'

const dir = path.resolve(process.argv[2])
const manifest = JSON.parse(readFileSync(path.join(dir, 'engine_manifest.json'), 'utf8'))
const engine = spawn(path.join(dir, manifest.command), ['--no-browser'], { cwd: dir, stdio: 'inherit' })
const failed = new Promise((_, reject) => {
  engine.on('error', reject)
  engine.on('exit', code => reject(new Error(`the engine stopped with code ${code}`)))
})
const get = async (at) => {
  for (let i = 0; ; i++) {
    try {
      const res = await fetch(`http://127.0.0.1:${manifest.port}${at}`)
      if (!res.ok) throw new Error(`${at}: ${res.status}`)
      return await res.json()
    } catch (error) {
      if (i === 20) throw error
      await new Promise(resolve => setTimeout(resolve, 500))
    }
  }
}
await Promise.race([failed, (async () => {
  const version = await get('/version'), speakers = await get('/speakers')
  if (version !== manifest.version || speakers[0].name !== 'Kohana') throw new Error(`version ${version}, ${speakers.length} voices, first ${speakers[0]?.name}`)
  console.log(`version ${version}, ${speakers.length} voices`)
})()])
engine.removeAllListeners('exit')
engine.kill()
