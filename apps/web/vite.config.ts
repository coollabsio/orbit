import { defineConfig } from 'vite'
import react, { reactCompilerPreset } from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import babel from '@rolldown/plugin-babel'
import openapi from '@orbit/api/generated/openapi.json' with { type: 'json' }
import { createHash } from 'node:crypto'
import { cpSync, existsSync, mkdirSync, readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { basename, dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const sourceHtml = readFileSync(new URL('./index.html', import.meta.url), 'utf8')
const bootstrapScript = sourceHtml.match(/<script>([\s\S]*?)<\/script>/)?.[1]
if (!bootstrapScript) throw new Error('theme bootstrap script is missing')
const cspScriptHash = `sha256-${createHash('sha256').update(bootstrapScript).digest('base64')}`

/**
 * Emoji files that Orbit serves itself (the production CSP has no CDN): the Twemoji images at `/assets/twemoji-<version>/<code>.svg`
 * and the emoji data at `/assets/emojibase-<version>/en/…`. The version in the path makes them immutable: the server
 * caches `/assets` for a year, so a browser downloads each file once. They stay in `node_modules`: the dev server
 * reads them from there and the build copies them into `dist`. The versions are those of the installed packages, as in
 * `src/lib/twemoji.ts`. The images are the `jdecked/twemoji` repository: its npm package of images stops at 15.0.0.
 */
const packageDir = (name: string): string => dirname(createRequire(import.meta.url).resolve(`${name}/package.json`))
const packageVersion = (name: string): string =>
  JSON.parse(readFileSync(join(packageDir(name), 'package.json'), 'utf8')).version
const twemojiVersion = packageVersion('twemoji-assets')
const emojibaseVersion = packageVersion('emojibase-data')
const pdfjsVersion = packageVersion('pdfjs-dist')
const emojiAssets = [
  { url: `/assets/twemoji-${twemojiVersion}/`, dir: join(packageDir('twemoji-assets'), 'assets/svg/'), files: /^[0-9a-f-]+\.svg$/, type: 'image/svg+xml' },
  { url: `/assets/emojibase-${emojibaseVersion}/en/shortcodes/`, dir: join(packageDir('emojibase-data'), 'en/shortcodes/'), files: /^github\.json$/, type: 'application/json' },
  { url: `/assets/emojibase-${emojibaseVersion}/en/`, dir: join(packageDir('emojibase-data'), 'en/'), files: /^(data|messages)\.json$/, type: 'application/json' },
  // pdf.js decoders for JPEG 2000 and JBIG2 images (scans): the JavaScript builds, as the CSP does not allow WebAssembly
  { url: `/assets/pdfjs-${pdfjsVersion}/wasm/`, dir: join(packageDir('pdfjs-dist'), 'wasm/'), files: /^(openjpeg|jbig2)_nowasm_fallback\.js$/, type: 'text/javascript' },
]

// https://vite.dev/config/
export default defineConfig({
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
      // `@orbit/editor` is a symlink under node_modules. Vite skips that folder, so a change in
      // packages/editor stays cached until this dev server starts again. The alias is the real source.
      '@orbit/editor': fileURLToPath(new URL('../../packages/editor/src', import.meta.url)),
    },
  },
  plugins: [
    react(),
    tailwindcss(),
    babel({ presets: [reactCompilerPreset()] }),
    {
      name: 'orbit-emoji-assets',
      configureServer(server) {
        server.middlewares.use((request, response, next) => {
          const path = (request.url ?? '').split('?')[0]
          const asset = emojiAssets.find((candidate) => path.startsWith(candidate.url))
          const name = asset ? basename(path) : ''
          if (!asset || !asset.files.test(name) || !existsSync(asset.dir + name)) return next()
          response.setHeader('Content-Type', asset.type)
          response.setHeader('Cache-Control', 'public, max-age=31536000, immutable')
          response.setHeader('ETag', `"${asset.url}"`)
          response.end(readFileSync(asset.dir + name))
        })
      },
      writeBundle(options) {
        for (const asset of emojiAssets) {
          const target = `${options.dir}${asset.url}`
          mkdirSync(target, { recursive: true })
          cpSync(asset.dir, target, { recursive: true, filter: (source) => source === asset.dir || asset.files.test(basename(source)) })
        }
      },
    },
    {
      // Sonner adds its CSS as a runtime <style> tag, which the production CSP (`style-src 'self'`) blocks and reports
      // as a console error. `src/components/ui/sonner.tsx` bundles the same CSS from `sonner/dist/styles.css`.
      name: 'orbit-sonner-no-runtime-css',
      apply: 'build',
      transform(code, id) {
        if (!/[\\/]sonner[\\/]dist[\\/]index\.m?js$/.test(id)) return
        const injector = 'function __insertCSS(code) {'
        if (!code.includes(injector)) throw new Error('sonner no longer defines __insertCSS: update the orbit-sonner-no-runtime-css plugin')
        return code.replace(injector, `${injector} return;`)
      },
    },
    {
      // The revision is a hash of the bundle, not the git commit: the same source gives the same `dist`, so the image
      // build reuses its cached web and server layers, and open tabs see a new version only when the app changed.
      // `NewVersionNotice` reads it from the `orbit-revision` meta tag and compares it with `/orbit-build.json`.
      name: 'orbit-build-manifest',
      apply: 'build',
      generateBundle: {
        order: 'post',
        handler(_options, bundle) {
          const index = bundle['index.html']
          if (index?.type !== 'asset') throw new Error('orbit-build-manifest: index.html is not in the bundle')
          const hash = createHash('sha256')
          for (const file of Object.values(bundle).sort((a, b) => a.fileName.localeCompare(b.fileName))) {
            hash.update(file.fileName).update(file.type === 'chunk' ? file.code : file.source)
          }
          const revision = hash.digest('hex').slice(0, 16)
          const html = String(index.source)
          if (!html.includes('</head>')) throw new Error('orbit-build-manifest: index.html has no </head>')
          index.source = html.replace('</head>', `  <meta name="orbit-revision" content="${revision}" />\n  </head>`)
          this.emitFile({
            type: 'asset',
            fileName: 'orbit-build.json',
            source: `${JSON.stringify({ contract: openapi.info.version, revision, csp_script_hash: cspScriptHash }, null, 2)}\n`,
          })
        },
      },
    },
  ],
  build: {
    rollupOptions: {
      // `pdf-embed.html` is the page the mobile app's WebView loads (`src/pdfEmbed.tsx`); the server serves it as a static file.
      input: {
        main: fileURLToPath(new URL('./index.html', import.meta.url)),
        'pdf-embed': fileURLToPath(new URL('./pdf-embed.html', import.meta.url)),
      },
    },
  },
  server: {
    port: 8888,
    allowedHosts: ['.ts.net'],
    proxy: {
      '/.well-known/oauth-': {
        target: process.env.VITE_API_PROXY ?? 'http://127.0.0.1:8080',
      },
      '^/oauth/(authorize|token|register|revoke)(\\?|$)': {
        target: process.env.VITE_API_PROXY ?? 'http://127.0.0.1:8080',
      },
      '/mcp': {
        target: process.env.VITE_API_PROXY ?? 'http://127.0.0.1:8080',
      },
      // Large-file links of sent mail (`/mail/f/<token>`); the rest of `/mail` is the app.
      '/mail/f/': {
        target: process.env.VITE_API_PROXY ?? 'http://127.0.0.1:8080',
      },
      '/api': {
        target: process.env.VITE_API_PROXY ?? 'http://127.0.0.1:8080',
        ws: true,
      },
    },
  },
})
