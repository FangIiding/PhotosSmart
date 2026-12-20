<script setup lang="ts">
import PortablePanel from "./PortablePanel.vue"
import NetworkPanel from "./NetworkPanel.vue"
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { TooltipProvider } from '@/components/ui/tooltip'
import {
  Sheet,
  SheetContent,
  SheetTrigger,
} from '@/components/ui/sheet'
import { useColorMode } from '@vueuse/core'
import { onMounted, onUnmounted, ref, watch } from 'vue'
import { UserPlus } from '@lucide/vue'
import { ConfigManager } from '../bindings/app/core'
import { Events } from '@wailsio/runtime'
import Button from "./components/ui/button/Button.vue"
import GoogleAccountSelect from './components/GoogleAccountSelect.vue'
import GoogleAuthSetup from "./components/GoogleAuthSetup.vue"
import './index.css'
import SettingsPanel from "./SettingsPanel.vue"
import Upload from './Upload.vue'
import { uploadManager } from './utils/UploadManager'
import Toaster from './components/ui/sonner/Sonner.vue'

import { toast } from "vue-sonner"
import { classifyUploadError, sanitizeErrorMessage } from "./utils/errorFormat"

useColorMode().value = "dark"

const { state: uploadState } = uploadManager
const copyButtonText = ref('复制为 JSON');

// Drag state for dual drop zones
const isDraggingFiles = ref(false)

// Album upload flow state
const showAlbumInput = ref(false)
const pendingFiles = ref<string[]>([])
const pendingFileCount = ref(0)

const selectedOption = ref('')
const resumeLast = async () => {
  if (selectedOption.value && window.confirm('按当前账号恢复上次中断的批次或重试失败文件。将重新查重，保留原件，按上次的相册设置处理。请确认原文件未变化。')) {
    await Events.Emit('resumeLast',selectedOption.value)
  }
}
const options = ref<string[]>([])
const accountNeedsTokenBinding = ref<Record<string, boolean>>({})
const albumNameOrKey = ref('')
const tokenBindingEmail = ref('')
const isExtractingTokenBinding = ref(false)
const isAccountSetupOpen = ref(false)
const removingAccount = ref('')

watch(selectedOption, async (newValue) => {
  if (newValue) {
    try {
      await ConfigManager.SetSelected(newValue)
      await updateTokenBindingPrompt(newValue)

    } catch (error) {
      console.error('Failed to update selected value:', error)
      toast.error('切换账号失败')
    }
  } else {
    tokenBindingEmail.value = ''
  }
})

async function updateTokenBindingPrompt(email: string) {
  tokenBindingEmail.value = accountNeedsTokenBinding.value[email] ? email : ''
}

async function refreshCredentials() {
  try {
    const state = await ConfigManager.GetAccounts()
    const nextNeedsTokenBinding: Record<string, boolean> = {}
    const nextOptions = state.accounts.map(account => {
      nextNeedsTokenBinding[account.email] = account.needsTokenBinding
      return account.email
    })

    accountNeedsTokenBinding.value = nextNeedsTokenBinding
    options.value = nextOptions
    selectedOption.value = state.selected || ''
    if (state.selected) {
      await updateTokenBindingPrompt(state.selected)
    } else {
      tokenBindingEmail.value = ''
    }
  } catch (error) {
    console.error('Failed to refresh Google accounts:', error)
    toast.error('无法读取账号列表', {
      description: error instanceof Error ? error.message : String(error),
    })
  }
}

async function addTokenBindingAliasFromADB() {
  if (!tokenBindingEmail.value) return

  isExtractingTokenBinding.value = true
  try {
    await ConfigManager.AddTokenBindingAliasFromADB(tokenBindingEmail.value)
    await refreshCredentials()
    tokenBindingEmail.value = ''
    toast.success('绑定密钥已添加')
  } catch (error) {
    console.error('添加绑定密钥失败:', error)
    toast.error('添加绑定密钥失败', {
      description: error instanceof Error ? error.message : String(error),
    })
  } finally {
    isExtractingTokenBinding.value = false
  }
}

async function removeCredentials(email: string) {
  removingAccount.value = email
  try {
    await ConfigManager.RemoveCredentials(email)

    const removedSelectedAccount = selectedOption.value === email
    await refreshCredentials()
    if (removedSelectedAccount && options.value.length > 0 && !selectedOption.value) {
      selectedOption.value = options.value[0]
    }
    toast.success('本地账号已移除')
    return true
  } catch (error) {
    console.error('Failed to remove credentials:', error)
    toast.error('无法移除本地账号')
    return false
  } finally {
    removingAccount.value = ''
  }
}

function openAccountSetup() {
  isAccountSetupOpen.value = true
}

onMounted(async () => {
  await refreshCredentials()

})

const handleCopyClick = () => {
  uploadManager.copyResultsAsJson();
  copyButtonText.value = '已复制';
  setTimeout(() => copyButtonText.value = '复制为 JSON', 1000);
};



// Global drag event handlers to detect file dragging
let dragLeaveTimeout: ReturnType<typeof setTimeout> | null = null

const onDragEnter = (e: DragEvent) => {
  if (!e.dataTransfer?.types.includes('Files')) return

  // Clear any pending drag leave timeout
  if (dragLeaveTimeout) {
    clearTimeout(dragLeaveTimeout)
    dragLeaveTimeout = null
  }

  isDraggingFiles.value = true
}

const onDragOver = (e: DragEvent) => {
  if (!e.dataTransfer?.types.includes('Files')) return
  e.preventDefault()

  // Clear any pending drag leave timeout - we're still dragging
  if (dragLeaveTimeout) {
    clearTimeout(dragLeaveTimeout)
    dragLeaveTimeout = null
  }
}

const onDragLeave = (e: DragEvent) => {
  if (!e.dataTransfer?.types.includes('Files')) return

  // Use timeout to detect if we've truly left the window
  // dragover will cancel this if we're still in the window
  if (dragLeaveTimeout) {
    clearTimeout(dragLeaveTimeout)
  }
  errorBuckets.forEach((bucket) => {
    if (bucket.timer) clearTimeout(bucket.timer)
  })
  errorBuckets.clear()
  dragLeaveTimeout = setTimeout(() => {
    isDraggingFiles.value = false
    dragLeaveTimeout = null
  }, 50)
}

const onDrop = () => {
  // Clear any pending timeout
  if (dragLeaveTimeout) {
    clearTimeout(dragLeaveTimeout)
    dragLeaveTimeout = null
  }

  // Delay resetting isDraggingFiles to allow Wails to process the drop target
  // before Vue re-renders and hides the drop zones
  setTimeout(() => {
    isDraggingFiles.value = false
  }, 100)
}

// Album upload confirmation
const confirmAlbumUpload = async () => {
  // Set album name in backend (not persisted to disk)
  await ConfigManager.SetAlbumName(albumNameOrKey.value)
  await ConfigManager.SetAlbumAutoMode(false)
  // Start upload with pending files
  Events.Emit('startUpload', { files: pendingFiles.value })
  showAlbumInput.value = false
  pendingFiles.value = []
  pendingFileCount.value = 0
  albumNameOrKey.value = '' // Reset for next upload
}

const cancelAlbumUpload = () => {
  showAlbumInput.value = false
  pendingFiles.value = []
  pendingFileCount.value = 0
  albumNameOrKey.value = '' // Reset on cancel too
}

const ERROR_TOAST_DURATION_MS = 3500
const ERROR_TOAST_HARD_DISMISS_MS = 3800

type ErrorBucket = {
  count: number
  timer: ReturnType<typeof setTimeout> | null
}
const errorBuckets = new Map<string, ErrorBucket>()

function showAggregatedErrorToast(key: string, title: string, description: string) {
  const toastId = `ps-err-${key}`
  const bucket = errorBuckets.get(key) ?? { count: 0, timer: null }
  bucket.count += 1
  if (bucket.timer) {
    clearTimeout(bucket.timer)
  }
  const heading = bucket.count > 1 ? `${title} (×${bucket.count})` : title
  toast.error(heading, {
    id: toastId,
    description,
    duration: ERROR_TOAST_DURATION_MS,
  })
  bucket.timer = setTimeout(() => {
    toast.dismiss(toastId)
    errorBuckets.delete(key)
  }, ERROR_TOAST_HARD_DISMISS_MS)
  errorBuckets.set(key, bucket)
}

// Handle album error event
const albumErrorHandler = (e: Event) => {
  const event = e as CustomEvent<{ AlbumName: string; Error: string }>
  const { AlbumName, Error } = event.detail
  const safeError = sanitizeErrorMessage(Error)
  if (!AlbumName) {
    showAggregatedErrorToast('album-general', '相册操作异常', safeError)
  } else if (Error.includes('404')) {
    showAggregatedErrorToast('album-404', '找不到相册', `相册 "${AlbumName}" 不存在或标识无效`)
  } else {
    showAggregatedErrorToast('album-write', '相册写入受阻', `${AlbumName}：${safeError}`)
  }
}

const uploadErrorHandler = (e: Event) => {
  const event = e as CustomEvent<{ FileName: string; Message: string }>
  const { FileName, Message } = event.detail
  const classified = classifyUploadError(Message)
  const desc = FileName && classified.key === 'generic'
    ? `${FileName}：${classified.summary}`
    : classified.summary
  showAggregatedErrorToast(classified.key, classified.title, desc)
}

onMounted(() => {
  document.addEventListener('dragenter', onDragEnter)
  document.addEventListener('dragleave', onDragLeave)
  document.addEventListener('dragover', onDragOver)
  document.addEventListener('drop', onDrop)
  window.addEventListener('albumError', albumErrorHandler)
  window.addEventListener('uploadError', uploadErrorHandler)

  // Listen for files-dropped event from backend
  Events.On('files-dropped', async (event: { data: { files: string[]; dropZone: string } }) => {
    const { files, dropZone } = event.data

    if (dropZone === 'album') {
      // Show album input screen
      pendingFiles.value = files
      pendingFileCount.value = files.length
      showAlbumInput.value = true
    } else {
      try {
        await ConfigManager.SetAlbumName('')
        await ConfigManager.SetAlbumAutoMode(dropZone === 'auto-album')
        await Events.Emit('startUpload', { files })
      } catch (error) {
        console.error('启动上传失败:', error)
        toast.error('启动上传失败', {
          description: error instanceof Error ? error.message : String(error),
        })
      }
    }
  })
})

onUnmounted(() => {
  document.removeEventListener('dragenter', onDragEnter)
  document.removeEventListener('dragleave', onDragLeave)
  document.removeEventListener('dragover', onDragOver)
  document.removeEventListener('drop', onDrop)
  window.removeEventListener('albumError', albumErrorHandler)
  window.removeEventListener('uploadError', uploadErrorHandler)
  if (dragLeaveTimeout) {
    clearTimeout(dragLeaveTimeout)
  }
  errorBuckets.forEach((bucket) => {
    if (bucket.timer) clearTimeout(bucket.timer)
  })
  errorBuckets.clear()
})
</script>

<template>
  <main
    class="w-screen h-screen flex flex-col items-center"
    style="--wails-draggable: drag"
  >
    <!-- Drop zones shown when dragging files -->
    <div
      v-if="!uploadState.isUploading && isDraggingFiles && options.length > 0"
      class="w-screen h-screen flex flex-col gap-3 p-6"
      style="--wails-draggable: none"
    >
      <div
        data-file-drop-target
        data-drop-zone="regular"
        class="flex-1 flex flex-col items-center justify-center border-2 border-dashed border-muted-foreground/50 rounded-xl transition-all duration-200 drop-zone"
      >
        <h2 class="text-xl font-semibold select-none text-muted-foreground">
          仅上传
        </h2>
        <p class="text-sm text-muted-foreground/70 mt-2 select-none text-center px-4">
          上传到图库，不加入相册
        </p>
      </div>
      <div
        data-file-drop-target
        data-drop-zone="album"
        class="flex-1 flex flex-col items-center justify-center border-2 border-dashed border-muted-foreground/50 rounded-xl transition-all duration-200 drop-zone"
      >
        <h2 class="text-xl font-semibold select-none text-muted-foreground">
          上传到指定相册
        </h2>
        <p class="text-sm text-muted-foreground/70 mt-2 select-none text-center px-4">
          输入相册名称后上传并加入相册
        </p>
      </div>
      <div
        data-file-drop-target
        data-drop-zone="auto-album"
        class="flex-1 flex flex-col items-center justify-center border-2 border-dashed border-muted-foreground/50 rounded-xl transition-all duration-200 drop-zone"
      >
        <h2 class="text-xl font-semibold select-none text-muted-foreground">
          自动创建相册
        </h2>
        <p class="text-sm text-muted-foreground/70 mt-2 select-none text-center px-4">
          按文件夹名称自动创建相册
        </p>
      </div>
    </div>

    <!-- Normal UI (not dragging) -->
    <div
      v-else-if="!uploadState.isUploading"
      class="w-screen h-screen flex flex-col items-center gap-4 max-w-lg px-6 py-8 overflow-y-auto"
      data-file-drop-target
    >
      <template v-if="options.length === 0">
        <div class="flex max-w-xs flex-col items-center gap-4 text-center">
          <div class="flex size-11 items-center justify-center rounded-full bg-muted text-muted-foreground">
            <UserPlus class="size-5" />
          </div>
          <div class="flex flex-col gap-1">
            <h1 class="text-xl font-semibold select-none">
              连接 Google 相册
            </h1>
            <p class="text-sm text-muted-foreground select-none">
              首次使用需在系统浏览器登录，并手动提供一次授权值。账号将由 Windows 加密保存在程序旁的 Data 目录。
            </p>
          </div>
          <Button
            class="cursor-pointer select-none"
            @click="openAccountSetup"
          >
            添加 Google 账号
          </Button>
        </div>
      </template>

      <template v-else>
        <!-- Show album input screen when files dropped on album zone -->
        <template v-if="showAlbumInput">
          <div
            class="flex flex-col items-center justify-center gap-6 p-8"
            style="--wails-draggable: none"
          >
            <h1 class="text-xl font-semibold select-none">
              上传到指定相册
            </h1>
            <p class="text-muted-foreground select-none">
              {{ pendingFileCount }} 个文件等待上传
            </p>

            <div class="flex flex-col gap-2 w-full max-w-xs">
              <Label
                for="album-input"
                class="text-muted-foreground text-sm"
              >相册名称或标识</Label>
              <Input
                id="album-input"
                v-model="albumNameOrKey"
                placeholder="请输入相册名称或 AF1Qip… 标识"
                autofocus
              />
            </div>

            <div class="flex gap-4">
              <Button
                variant="outline"
                class="cursor-pointer select-none"
                @click="cancelAlbumUpload"
              >
                取消
              </Button>
              <Button
                class="cursor-pointer select-none"
                :disabled="!albumNameOrKey.trim()"
                @click="confirmAlbumUpload"
              >
                上传
              </Button>
            </div>
          </div>
        </template>

        <!-- Normal UI when not dragging -->
        <template v-else>
          <h1 class="text-xl font-semibold select-none">
            拖入照片、视频或文件夹即可上传
          </h1>
          <GoogleAccountSelect
            v-model="selectedOption"
            :options="options"
            :removing-account="removingAccount"
            @item-removed="removeCredentials"
            @add="openAccountSetup"
          />
          <div
            v-if="tokenBindingEmail"
            class="w-full max-w-xs border rounded-lg p-3 flex flex-col gap-3"
            style="--wails-draggable: none"
          >
            <p class="text-sm text-muted-foreground">
              该凭据需要原安卓设备提供绑定密钥。
            </p>
            <Button
              class="cursor-pointer select-none"
              :disabled="isExtractingTokenBinding"
              @click="addTokenBindingAliasFromADB"
            >
              {{ isExtractingTokenBinding ? '正在读取…' : '通过 ADB 读取' }}
            </Button>
          </div>

          <NetworkPanel />
          <Button variant="outline" @click="resumeLast">恢复上次任务 / 重试失败文件</Button>
          <Sheet>
            <SheetTrigger>
              <Button
                variant="outline"
                class="cursor-pointer select-none"
              >
                上传设置
              </Button>
            </SheetTrigger>
            <SheetContent side="bottom" class="max-h-[90vh] overflow-y-auto">
              <TooltipProvider disable-hoverable-content>
                <SettingsPanel />
              </TooltipProvider>
            </SheetContent>
          </Sheet>

          <div
            v-if="uploadState.uploadedFiles > 0 || uploadState.results.fail.length > 0"
            class="flex flex-col items-center gap-2 border rounded-lg p-5 mt-5"
          >
            <h2 class="text-l font-semibold select-none ">
              上传结果
            </h2>
            <Label class="text-muted-foreground">成功： {{ uploadState.results.success.length }}</Label>
            <Label class="text-muted-foreground">失败：{{ uploadState.results.fail.length }}</Label>
            <Label class="text-muted-foreground">跳过：{{ uploadState.results.skipped.length }}</Label>
            <Label class="text-muted-foreground">警告：{{ uploadState.results.warnings.length }}</Label>
            <Button
              variant="outline"
              class="cursor-pointer select-none min-w-[125px]"
              @click="handleCopyClick"
            >
              {{ copyButtonText }}
            </Button>
          </div>
        </template>
      </template>
      <PortablePanel v-if="!showAlbumInput" :has-accounts="options.length > 0" @reset="refreshCredentials" />
    </div>
    <div
      v-if="uploadState.isUploading"
      class="w-full h-full"
    >
      <Upload />
    </div>
    <GoogleAuthSetup
      v-model:open="isAccountSetupOpen"
      @account-added="refreshCredentials"
    />
    <Toaster
      position="bottom-center"
      rich-colors
      expand
      :duration="3500"
      :visible-toasts="4"
    />
  </main>
</template>
