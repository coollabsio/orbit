import { cn } from 'cn'

/** The green "live" wave of a conversation with a call. Still when the user asks for less motion. */
export function LiveWave({ className }: { className?: string }) {
  return (
    <span className={cn('inline-flex h-2.5 items-center gap-[1.5px] text-emerald-500', className)} aria-hidden>
      {[0.2, 0.5, 0.8].map((delay, index) => (
        <span
          key={delay}
          className="w-[2px] origin-center rounded-[1px] bg-current motion-safe:animate-call-wave"
          style={{ height: [4, 10, 7][index], animationDelay: `-${delay}s` }}
        />
      ))}
    </span>
  )
}
