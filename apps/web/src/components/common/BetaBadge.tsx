import { cn } from 'cn'

/** Marks a feature that is still in beta. It takes the text color of its parent. */
export function BetaBadge({ className }: { className?: string }) {
  return (
    <span className={cn('inline-flex h-4 shrink-0 items-center rounded-full border border-current px-1.5 text-[0.625rem] leading-none font-medium tracking-wide uppercase opacity-60', className)}>
      Beta
    </span>
  )
}
