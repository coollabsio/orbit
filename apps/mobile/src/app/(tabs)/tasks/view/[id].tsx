import { useLocalSearchParams } from 'expo-router'

import { TaskList } from '../index'

/** A saved view's tasks (the web's `/views/<id>`). */
export default function SavedViewScreen() {
  const { id } = useLocalSearchParams<{ id: string }>()
  return <TaskList savedViewId={id} />
}
