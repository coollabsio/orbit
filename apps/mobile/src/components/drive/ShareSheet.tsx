import { router } from 'expo-router'
import { useMemo, useState } from 'react'
import { Alert, ScrollView, View } from 'react-native'

import type { DriveShareRoleBody } from '@orbit/api/generated/types.gen'

import { loadFailed } from '../../drive/browse'
import { accessGroups, driveErrorMessage, drivePeople, roleLabel, shareRoleOptions } from '../../drive/shareLib'
import { useAccess, useItem, useRemoveShare, useSetShare } from '../../hooks/drive'
import { useOrbit } from '../../orbit-context'
import { useMembers } from '../../queries'
import { alpha, useTheme } from '../../theme'
import { Button, ErrorView, HeaderTitle, IconButton, LabelTip, LoadingView, PaneHeader, SafeAreaView, Text } from '../../ui'
import { MemberPicker } from '../chat/ChannelSheets'
import { InitialAvatar, Note, Select } from '../settings/Shell'

const COMMENTER_TIP = 'Can view now; comments arrive with Documents, Sheets and Slides.'
const ADD_TIP = 'Workspace members only; guests cannot open Drive files. Whoever you add also reaches everything inside a folder.'

const back = () => (router.canGoBack() ? router.back() : router.replace('/drive'))

/**
 * Share an item with workspace members (never guests) and see who has access and through what: a direct share, a folder
 * above, the drive's members or the linked project. Someone who cannot edit the item only reads the list (the web's
 * `ShareDialog`). `modal`: the screen is inside the file viewer's modal, with no top bar above it.
 */
export function ShareSheet({ itemId, modal }: { itemId: string; modal?: boolean }) {
  const edges = modal ? (['top', 'bottom', 'left', 'right'] as const) : (['left', 'right'] as const)
  const { colors } = useTheme()
  const { user } = useOrbit()
  const view = useItem(itemId)
  const access = useAccess(itemId)
  const members = useMembers()
  const setShare = useSetShare()
  const removeShare = useRemoveShare()
  const [chosen, setChosen] = useState<string[]>([])
  const [role, setRole] = useState<DriveShareRoleBody>('viewer')
  const [error, setError] = useState<string | null>(null)

  const item = view.data?.item
  const roles = shareRoleOptions(view.data?.role ?? item?.role)
  const canShare = roles.length > 0
  const person = useMemo(() => new Map((members.data ?? []).map((member) => [member.user_id, member])), [members.data])
  const folders = useMemo(() => new Map((view.data?.path ?? []).map((crumb) => [crumb.id, crumb.name])), [view.data])
  const groups = access.data ? accessGroups(access.data, (id) => folders.get(id) ?? 'a folder') : []
  const people = drivePeople(members.data ?? [], user.id, access.data?.shares.map((share) => share.user_id) ?? [])
  const busy = setShare.isPending || removeShare.isPending
  const nameOf = (userId: string) => person.get(userId)?.display_name ?? 'Former member'
  const roleOptions = roles.map((value) => ({ value, label: roleLabel(value) }))

  const share = async () => {
    if (!item) return
    setError(null)
    const failed: string[] = []
    for (const userId of chosen) {
      try {
        await setShare.mutateAsync({ itemId: item.id, userId, role })
      } catch (reason) {
        failed.push(userId)
        setError(driveErrorMessage(reason, 'The item was not shared. Try again.'))
      }
    }
    setChosen(failed)
    if (failed.length === 0) Alert.alert(`Shared “${item.name}”`)
  }

  const header = (
    <PaneHeader className="min-h-12 px-3">
      <IconButton icon="back" label="Back" color={alpha(colors.mutedForeground, 0.7)} onPress={back} />
      <HeaderTitle>{item ? `Share “${item.name}”` : 'Share'}</HeaderTitle>
    </PaneHeader>
  )
  if (view.isPending) {
    return (
      <SafeAreaView edges={edges} className="flex-1 bg-background">
        {header}
        <LoadingView />
      </SafeAreaView>
    )
  }
  if (loadFailed(view) || !item) {
    return (
      <SafeAreaView edges={edges} className="flex-1 bg-background">
        {header}
        <ErrorView error={view.error} onRetry={() => void view.refetch()} />
      </SafeAreaView>
    )
  }

  return (
    <SafeAreaView edges={edges} className="flex-1 bg-background">
      {header}
      <ScrollView keyboardShouldPersistTaps="handled" contentContainerClassName="gap-5 p-4 pb-8">
        {canShare ? (
          <View className="gap-3">
            <LabelTip label="Add people" text={ADD_TIP} />
            <MemberPicker people={people} selectedIds={chosen} onChange={setChosen} />
            <View className="gap-1.5">
              {role === 'commenter' ? <LabelTip label="Role" text={COMMENTER_TIP} /> : <Text className="font-noto-medium text-[14px] leading-[19.25px]">Role</Text>}
              <View className="flex-row items-center gap-2">
                <View className="w-40">
                  <Select label="Role for new people" value={role} options={roleOptions} onChange={setRole} />
                </View>
                <Button label={setShare.isPending ? 'Sharing…' : 'Share'} disabled={chosen.length === 0 || busy} onPress={() => void share()} />
              </View>
            </View>
            {error ? <Text className="text-[12px] text-destructive">{error}</Text> : null}
          </View>
        ) : null}

        <View className="gap-3">
          <Text accessibilityRole="header" className="font-noto-medium text-[14px]">
            Who has access
          </Text>
          {access.isPending ? <Note loading>Loading…</Note> : null}
          {loadFailed(access) ? <Note error>The list could not be loaded.</Note> : null}
          {groups.map((group) => (
            <View key={group.key} className="gap-1">
              <Text className="text-[12px] font-noto-medium text-muted-foreground">{group.label}</Text>
              {group.key === 'project' ? <Text className="text-[13px] text-muted-foreground">Everyone who can see the project is an editor.</Text> : null}
              {group.rows.map((row) => (
                <View key={row.userId} className="min-h-11 flex-row items-center gap-2.5">
                  <InitialAvatar name={nameOf(row.userId)} size={28} />
                  <Text numberOfLines={1} className="min-w-0 flex-1 text-[14px]">
                    {nameOf(row.userId)}
                  </Text>
                  {group.direct && canShare ? (
                    <>
                      <View className="w-32">
                        <Select
                          size="sm"
                          label={`Role of ${nameOf(row.userId)}`}
                          value={row.role as DriveShareRoleBody}
                          options={roleOptions}
                          disabled={busy}
                          onChange={(next) => setShare.mutate({ itemId: item.id, userId: row.userId, role: next }, { onError: (reason) => Alert.alert(driveErrorMessage(reason, 'The role was not changed.')) })}
                        />
                      </View>
                      {row.userId === user.id ? null : (
                        <IconButton
                          icon="x"
                          label={`Remove ${nameOf(row.userId)}`}
                          disabled={busy}
                          onPress={() => removeShare.mutate({ itemId: item.id, userId: row.userId }, { onError: (reason) => Alert.alert(driveErrorMessage(reason, 'The share was not removed.')) })}
                        />
                      )}
                    </>
                  ) : (
                    <Text className="text-[12px] text-muted-foreground">{roleLabel(row.role)}</Text>
                  )}
                </View>
              ))}
            </View>
          ))}
        </View>
      </ScrollView>
    </SafeAreaView>
  )
}
