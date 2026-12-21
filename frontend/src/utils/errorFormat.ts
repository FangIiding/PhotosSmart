export interface ClassifiedError {
  key: string
  title: string
  summary: string
}

export function sanitizeErrorMessage(raw: string): string {
  let msg = (raw || '').replace(/^Error:\s*/i, '')
  // Hide raw binary / control bytes and protobuf garbage
  msg = msg.replace(/[\x00-\x08\x0B\x0C\x0E-\x1F\x7F\uFFFD]+/g, ' ')
  // Hide account emails
  msg = msg.replace(/[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}/g, '[账号已隐藏]')
  // Hide internal service paths and numeric project / service IDs
  msg = msg.replace(/photosdata-pa\.googleapis\.com\/[^\s]+/gi, 'Google 相册接口')
  msg = msg.replace(/(?:project(?:_number|_id)?|consumer|projects?)\s*[:=/#-]?\s*\d{6,}/gi, '[服务标识已隐藏]')
  msg = msg.replace(/\b\d{10,}\b/g, '[已脱敏]')
  msg = msg.replace(/\s+/g, ' ').trim()
  if (!msg) return '发生未知错误'
  if (msg.length > 120) {
    return msg.slice(0, 120) + '…'
  }
  return msg
}

export function classifyUploadError(raw: string): ClassifiedError {
  const sanitized = sanitizeErrorMessage(raw)
  const lower = raw.toLowerCase()

  if (lower.includes('429') || lower.includes('rate_limit') || raw.includes('限流')) {
    return {
      key: 'rate-limit',
      title: '触发服务端限流 (HTTP 429)',
      summary: '已自动进入共享冷却队列，等待配额恢复',
    }
  }
  if (lower.includes('409') || raw.includes('提交冲突')) {
    return {
      key: 'conflict',
      title: '提交冲突 (HTTP 409)',
      summary: '正在核对云端入库状态并拆批重试',
    }
  }
  if (lower.includes('401') || lower.includes('403') || raw.includes('授权')) {
    return {
      key: 'auth',
      title: '账号授权异常',
      summary: '请检查当前账号授权是否有效',
    }
  }
  if (/http\s*5\d\d|status\s*5\d\d/.test(lower) || raw.includes('服务端暂时异常')) {
    return {
      key: 'server',
      title: '服务端暂时异常',
      summary: '接口暂时波动，程序会自动重试',
    }
  }
  if (raw.includes('Google 拒绝入库') || raw.includes('code=3')) {
    return {
      key: 'media-rejected',
      title: '部分文件被 Google 拒绝入库',
      summary: sanitized,
    }
  }
  if (raw.includes('上传凭据已过期') || raw.includes('code=5')) {
    return {
      key: 'token-expired',
      title: '上传凭据已过期',
      summary: sanitized,
    }
  }
  if (raw.includes('查重')) {
    return {
      key: 'dedupe',
      title: '云端查重失败',
      summary: sanitized,
    }
  }
  if (
    raw.includes('连接中断') ||
    raw.includes('超时') ||
    raw.includes('网络') ||
    lower.includes('timeout') ||
    lower.includes('connection')
  ) {
    return {
      key: 'network',
      title: '网络连接波动',
      summary: sanitized,
    }
  }
  return {
    key: 'generic',
    title: '上传失败',
    summary: sanitized,
  }
}
