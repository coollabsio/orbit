import { Badge } from '@/components/ui/badge'
import { cn } from 'cn'

/** Marks an agent: a member for an AI agent or bot that acts through API tokens. */
export function AgentBadge({ className }: { className?: string }) {
  return (
    <Badge data-slot="agent-badge" variant="secondary" className={cn('h-4 px-1.5 text-[0.625rem]', className)}>
      Agent
    </Badge>
  )
}
