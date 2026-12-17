import type { EntityRef } from '@orbit/assistant'
import { useQuery } from '@tanstack/react-query'
import { type Href, router } from 'expo-router'
import type { ReactNode } from 'react'
import { Pressable, View } from 'react-native'

import { keys } from '../../data/keys'
import * as api from '../../data/orbit'
import { useThread } from '../../hooks/mail'
import { useOrbit } from '../../orbit-context'
import { useLabels, usePeople, useProjects } from '../../queries'
import { useTheme } from '../../theme'
import { Avatar, Text } from '../../ui'
import { ProjectMark } from '../../ui/ProjectMark'

// Entities the assistant names by id, shown live: the app loads the name, so a view never shows a stale or invented
// one. Until the data arrives, a plain word stands in.

/** Where an entity opens. The sheet closes on the way, as a pull request's task link does. */
export function entityHref(kind: string, id: string): string | null {
  const encoded = encodeURIComponent(id)
  switch (kind) {
    case 'task':
      return `/tasks/${encoded}`
    case 'doc':
      return `/docs/${encoded}`
    case 'mail_thread':
    case 'mail':
      return `/mail/${encoded}`
    case 'project':
      return `/tasks/project/${encoded}`
    default:
      return null
  }
}

export function openEntity(kind: string, id: string): void {
  const href = entityHref(kind, id)
  if (href) router.dismissTo(href as Href)
}

function Shown({ href, label, children }: { href?: string | null; label: string; children: ReactNode }) {
  const row = <View className="min-w-0 shrink flex-row items-center gap-1.5">{children}</View>
  if (!href) return row
  return (
    <Pressable accessibilityRole="link" accessibilityLabel={label} onPress={() => router.dismissTo(href as Href)} className="min-w-0 shrink active:opacity-60">
      {row}
    </Pressable>
  )
}

const name = 'min-w-0 shrink text-[13px] leading-[19px] text-foreground'

export function TaskRef({ id, plain = false }: { id: string; plain?: boolean }) {
  const { client, workspaceId } = useOrbit()
  const task = useQuery({ queryKey: keys.task(workspaceId, id), queryFn: () => api.task(client, workspaceId, id), enabled: id !== '' }).data
  const key = useProjects().data?.find((project) => project.id === task?.project_id)?.key
  const title = task?.title ?? 'Task'
  return (
    <Shown href={plain ? null : entityHref('task', id)} label={title}>
      {key && task ? <Text className="text-[12px] leading-[19px] text-muted-foreground">{`${key}-${task.number}`}</Text> : null}
      <Text numberOfLines={1} className={name}>{title}</Text>
    </Shown>
  )
}

export function DocRef({ id }: { id: string }) {
  const { client, workspaceId } = useOrbit()
  const page = useQuery({ queryKey: keys.page(workspaceId, id), queryFn: () => api.page(client, workspaceId, id), enabled: id !== '' }).data
  const title = page?.title || 'Untitled doc'
  return (
    <Shown href={entityHref('doc', id)} label={title}>
      {page?.icon ? <Text className="text-[13px]">{page.icon}</Text> : null}
      <Text numberOfLines={1} className={name}>{title}</Text>
    </Shown>
  )
}

export function PersonRef({ id }: { id: string }) {
  const person = usePeople().find((member) => member.id === id)
  const label = person?.name ?? 'Someone'
  return (
    <Shown label={label}>
      <Avatar id={id} name={label} size={18} />
      <Text numberOfLines={1} className={name}>{label}</Text>
    </Shown>
  )
}

export function ProjectRef({ id }: { id: string }) {
  const project = useProjects().data?.find((item) => item.id === id)
  const label = project?.name ?? 'Project'
  return (
    <Shown href={entityHref('project', id)} label={label}>
      {project ? <ProjectMark project={project} className="size-2.5 rounded-full" /> : null}
      <Text numberOfLines={1} className={name}>{label}</Text>
    </Shown>
  )
}

export function LabelRef({ id }: { id: string }) {
  const { colors } = useTheme()
  const label = useLabels().data?.find((item) => item.id === id)
  return (
    <Shown label={label?.name ?? 'Label'}>
      <View className="size-2 rounded-full" style={{ backgroundColor: label?.color ?? colors.mutedForeground }} />
      <Text numberOfLines={1} className={name}>{label?.name ?? 'Label'}</Text>
    </Shown>
  )
}

export function MailThreadRef({ id }: { id: string }) {
  const thread = useThread(id).data?.thread
  const subject = thread?.subject || 'Mail thread'
  return (
    <Shown href={entityHref('mail_thread', id)} label={subject}>
      <Text numberOfLines={1} className={name}>{subject}</Text>
    </Shown>
  )
}

/** The live entity of an id argument, or the id itself for a kind the app does not load. */
export function EntityRefView({ kind, id }: { kind: EntityRef; id: string }) {
  switch (kind) {
    case 'task':
      return <TaskRef id={id} />
    case 'doc':
      return <DocRef id={id} />
    case 'person':
      return <PersonRef id={id} />
    case 'project':
      return <ProjectRef id={id} />
    case 'label':
      return <LabelRef id={id} />
    case 'mail':
      return <MailThreadRef id={id} />
    default:
      return <Text className="text-[12px] text-muted-foreground">{id}</Text>
  }
}
