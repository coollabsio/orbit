import { useLayoutEffect, useRef, useState } from 'react'
import { ArrowUp, Stop } from 'reicon-react'
import { cn } from 'cn'
import { Button } from '@/components/ui/button'

const maxHeight = 200

/**
 * The message box. Enter sends, Shift+Enter starts a new line. While a run works, Stop ends it; while the run waits
 * on an approval or an answer, the box says so and stays closed. It never fades: it is where the person returns.
 */
export function Composer({
  onSend,
  onStop,
  busy,
  waitingFor,
  autoFocus = true,
}: {
  onSend: (text: string) => void
  onStop?: () => void
  busy: boolean
  waitingFor?: 'approval' | 'input' | null
  autoFocus?: boolean
}) {
  const [text, setText] = useState('')
  const box = useRef<HTMLTextAreaElement>(null)
  useLayoutEffect(() => {
    const el = box.current
    if (!el) return
    el.style.height = 'auto'
    el.style.height = `${Math.min(el.scrollHeight, maxHeight)}px`
  }, [text])
  const blocked = busy || !!waitingFor
  const send = () => {
    const message = text.trim()
    if (!message || blocked) return
    onSend(message)
    setText('')
  }
  const placeholder = waitingFor === 'approval' ? 'Approve or deny above to go on' : waitingFor === 'input' ? 'Answer above to go on' : 'Ask about tasks, docs or mail'
  return (
    <form
      className="flex items-end gap-2 rounded-xl border border-border bg-card p-1.5 pl-3 focus-within:border-ring"
      onSubmit={(event) => {
        event.preventDefault()
        send()
      }}
    >
      <textarea
        ref={box}
        aria-label="Message the assistant"
        autoFocus={autoFocus}
        rows={1}
        value={text}
        disabled={!!waitingFor}
        placeholder={placeholder}
        className="min-h-8 flex-1 resize-none bg-transparent py-1.5 text-sm outline-none placeholder:text-muted-foreground disabled:cursor-not-allowed"
        onChange={(event) => setText(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === 'Enter' && !event.shiftKey && !event.nativeEvent.isComposing) {
            event.preventDefault()
            send()
          }
        }}
      />
      {(busy || waitingFor) && onStop ? (
        <Button type="button" size="icon" variant="secondary" aria-label="Stop" className="assistant-press shrink-0 rounded-lg" onClick={onStop}>
          <Stop className="size-4" />
        </Button>
      ) : (
        <Button type="submit" size="icon" aria-label="Send" disabled={!text.trim() || blocked} className={cn('assistant-press shrink-0 rounded-lg')}>
          <ArrowUp className="size-4" />
        </Button>
      )}
    </form>
  )
}
