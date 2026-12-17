import { MagicStar } from 'reicon-react'
import { cn } from 'cn'
import { Tip } from '@/components/common/Tip'
import { useShortcutTitle } from '@/shortcuts/shortcutText'
import { useAssistantReady } from './AssistantPanel'
import { toggleAssistant, useAssistantPanel } from './useAssistantContext'

/** Opens and closes the assistant panel, beside Activity. Absent while the assistant is not ready. */
export function AssistantButton({ topbar = false }: { /** The phone top bar's look. */ topbar?: boolean }) {
  const ready = useAssistantReady()
  const { open } = useAssistantPanel()
  const tip = useShortcutTitle('assistant.toggle', 'Assistant')
  if (!ready) return null
  return (
    <Tip label={tip} side="bottom">
      <button
        type="button"
        aria-label="Assistant"
        aria-pressed={open}
        data-active={open}
        onClick={toggleAssistant}
        className={cn(
          'assistant-press relative flex shrink-0 items-center justify-center rounded-md transition-colors outline-none focus-visible:outline-1 focus-visible:outline-primary',
          topbar
            ? 'size-9 rounded-lg text-muted-foreground hover:bg-muted hover:text-foreground data-[active=true]:bg-muted data-[active=true]:text-foreground'
            : 'size-8 text-sidebar-nav hover:bg-black/4 hover:text-sidebar-nav-active data-[active=true]:bg-black/4 data-[active=true]:text-sidebar-nav-active dark:hover:bg-white/5 dark:data-[active=true]:bg-white/5',
        )}
      >
        <MagicStar className={topbar ? 'size-5' : 'size-[18px] opacity-90'} />
      </button>
    </Tip>
  )
}
