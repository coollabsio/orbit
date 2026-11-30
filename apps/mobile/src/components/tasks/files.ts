import * as DocumentPicker from 'expo-document-picker'
import { Directory, File, Paths } from 'expo-file-system'
import * as ImagePicker from 'expo-image-picker'

import type { PickedFile } from '../../data/tasks'
import type { DrivePickedFile } from '../../drive/driveLib'
import { uploadPart } from '../../upload-part'

export type FileSource = 'photos' | 'files'

/** Adds the part to send for each picked file (`src/upload-part.ts`). */
const withParts = (files: Omit<PickedFile, 'blob'>[]): Promise<PickedFile[]> =>
  Promise.all(files.map(async (file) => ({ ...file, blob: await uploadPart(file.uri, file.name) })))

/**
 * For Drive: the originals. Photos and videos keep their quality and format (`quality: 1`, and on iOS the current
 * representation, so HEIC and video are not transcoded), and nothing is copied: the upload streams each file from its uri.
 */
export async function pickFiles(source: FileSource, options: { original: true }): Promise<DrivePickedFile[]>
/** Photos from the library (JPEG, so HEIC photos upload as images the web shows) or any files. `[]` when cancelled. */
export async function pickFiles(source: FileSource): Promise<PickedFile[]>
export async function pickFiles(source: FileSource, options?: { original?: boolean }): Promise<PickedFile[] | DrivePickedFile[]> {
  if (options?.original) {
    if (source === 'photos') {
      const result = await ImagePicker.launchImageLibraryAsync({
        mediaTypes: ['images', 'videos'],
        allowsMultipleSelection: true,
        quality: 1,
        preferredAssetRepresentationMode: ImagePicker.UIImagePickerPreferredAssetRepresentationMode.Current,
      })
      if (result.canceled) return []
      return result.assets.map((asset, index) => ({
        name: asset.fileName ?? `${asset.type === 'video' ? 'video' : 'photo'}-${index + 1}.${asset.type === 'video' ? 'mp4' : 'jpg'}`,
        mimeType: asset.mimeType ?? (asset.type === 'video' ? 'video/mp4' : 'image/jpeg'),
        uri: asset.uri,
        size: asset.fileSize,
      }))
    }
    const result = await DocumentPicker.getDocumentAsync({ multiple: true, copyToCacheDirectory: true })
    if (result.canceled) return []
    return result.assets.map((asset) => ({ name: asset.name, mimeType: asset.mimeType ?? 'application/octet-stream', uri: asset.uri, size: asset.size, lastModified: asset.lastModified }))
  }
  if (source === 'photos') {
    const result = await ImagePicker.launchImageLibraryAsync({ mediaTypes: ['images'], allowsMultipleSelection: true, quality: 0.85 })
    if (result.canceled) return []
    return withParts(result.assets.map((asset, index) => ({
      name: asset.fileName ?? `photo-${index + 1}.jpg`,
      mimeType: asset.mimeType ?? 'image/jpeg',
      uri: asset.uri })))
  }
  const result = await DocumentPicker.getDocumentAsync({ multiple: true, copyToCacheDirectory: true })
  if (result.canceled) return []
  return withParts(result.assets.map((asset) => ({ name: asset.name, mimeType: asset.mimeType ?? 'application/octet-stream', uri: asset.uri })))
}

/**
 * Downloads an attachment with the session token (never in the URL) into the cache and opens it in the system
 * preview: Quick Look on iOS, the app for its type on Android.
 */
export async function openFile(url: string, name: string, token: string): Promise<void> {
  const folder = new Directory(Paths.cache, 'attachments', String(Date.now()))
  folder.create({ intermediates: true, idempotent: true })
  const file = await File.downloadFileAsync(url, new File(folder, name.replace(/[/\\]/g, '_') || 'file'), { headers: { Authorization: `Bearer ${token}` }, idempotent: true })
  await file.preview()
}
