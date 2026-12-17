/**
 * Registers the DOM globals. This is its own preload, listed before `setup.ts`, because react-dom looks for `window`
 * and `document` once, when it is first loaded: without them it decides the `input` event is unsupported and ignores
 * `change` events on text inputs. In one file Bun loads `@testing-library/react` (and with it react-dom) before
 * the registration runs, whatever the order of the imports.
 */
import { GlobalRegistrator } from '@happy-dom/global-registrator'

// happy-dom puts Node's stream classes (TransformStream is Node's `Transform`) in place of the web ones a browser
// has, and code that pipes a fetch body (the AI SDK) then fails. Keep Bun's own.
const streamNames = ['ReadableStream', 'WritableStream', 'TransformStream', 'TextDecoderStream', 'TextEncoderStream'] as const
const streams = streamNames.map((name) => [name, globalThis[name]] as const)

GlobalRegistrator.register({ url: 'http://localhost/' })

for (const [name, value] of streams) Object.defineProperty(globalThis, name, { value, configurable: true, writable: true })

// happy-dom has no layout. A virtual list (TanStack Virtual) mounts the lines that fit its scroller, so the scroller
// is tall and each line is 1px high: every line is in the DOM, and line N starts at N px.
Object.defineProperty(HTMLElement.prototype, 'offsetHeight', {
  configurable: true,
  get(this: HTMLElement) { return 'virtualScroller' in this.dataset ? 100_000 : 'index' in this.dataset ? 1 : 0 },
})
