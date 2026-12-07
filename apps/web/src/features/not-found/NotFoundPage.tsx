import { Link, useLocation } from 'react-router'
import { LinkBroken } from 'reicon-react'
import { EmptyState } from '@/components/common/EmptyState'
import { buttonVariants } from '@/components/ui/button'

/** Any address the app has no page for. */
export function NotFoundPage() {
  const { pathname } = useLocation()
  return (
    <div className="flex flex-1 items-center justify-center p-6">
      <EmptyState
        icon={LinkBroken}
        title="Page not found"
        description={`There is no page at ${pathname}. The link may be old or mistyped.`}
        action={<Link to="/" className={buttonVariants({ variant: 'outline' })}>Go to home</Link>}
      />
    </div>
  )
}
