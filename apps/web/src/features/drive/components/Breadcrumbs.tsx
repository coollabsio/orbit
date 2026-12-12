import { Fragment } from 'react'
import { Link } from 'react-router'
import { cn } from 'cn'
import type { DriveCrumb } from '@orbit/api/generated/types.gen'
import { Breadcrumb, BreadcrumbItem, BreadcrumbLink, BreadcrumbList, BreadcrumbPage, BreadcrumbSeparator } from '@/components/ui/breadcrumb'
import type { BrowserViewProps } from './DriveList'

interface BreadcrumbsProps {
  driveId: string
  /** `My Drive`, the shared drive's name, or `Shared with me` for a drive the caller is not in. */
  driveName: string
  /** The path to the open folder, top first, the folder itself last. Empty at the drive root. */
  path: DriveCrumb[]
  /** Where the first step leads; `/drive/shared` is not the drive's root, so nothing can be dropped on it. */
  rootTo: string
  dropProps: BrowserViewProps['dropProps']
  overKey: string | null
}

/** The drive, then the folders down to the open one. Each step is also a drop target: drop items there to move them. */
export function Breadcrumbs({ driveId, driveName, path, rootTo, dropProps, overKey }: BreadcrumbsProps) {
  const steps = [{ id: null as string | null, name: driveName }, ...path]
  return (
    <Breadcrumb className="min-w-0 flex-1">
      <BreadcrumbList className="flex-nowrap">
        {steps.map((step, index) => {
          const last = index === steps.length - 1
          const key = step.id ?? 'root'
          const drop = last || (!step.id && rootTo === '/drive/shared') ? {} : dropProps({ driveId, parentId: step.id })
          const to = step.id ? `/drive/${driveId}/${step.id}` : rootTo
          return (
            <Fragment key={key}>
              {index > 0 ? <BreadcrumbSeparator /> : null}
              <BreadcrumbItem className={cn('min-w-0 rounded-md', overKey === key && 'bg-primary/10 text-primary')} {...drop}>
                {last ? <BreadcrumbPage className="truncate">{step.name}</BreadcrumbPage> : <BreadcrumbLink className="truncate" render={<Link to={to} />}>{step.name}</BreadcrumbLink>}
              </BreadcrumbItem>
            </Fragment>
          )
        })}
      </BreadcrumbList>
    </Breadcrumb>
  )
}
