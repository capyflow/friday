// 设置 → 数据与系统 → 手机连接：局域网门开关（admin.tls.enabled）。
// 开关写回 config.yaml 并运行期挂/摘门（不用重启）；失败要回读实况，不能
// 让界面停在没生效的勾选上。
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import PairingSection from '../src/components/settings/PairingSection.vue'
import { api } from '../src/api.js'
import { toast } from '../src/store.js'

vi.mock('../src/api.js', () => ({ api: vi.fn() }))
vi.mock('../src/store.js', () => ({
  store: {},
  toast: vi.fn(),
  toastState: { show: false, err: false, text: '' },
  hideModal: vi.fn(),
  modalState: { show: false, title: '', text: '' },
}))

const gate = (over = {}) => ({ enabled: false, active: false, port: 45679, ...over })

async function show(gateState) {
  api.mockImplementation(async (method, url, body) => {
    if (method === 'GET' && url === '/api/pair/tls') return gate(gateState)
    if (method === 'POST' && url === '/api/pair/tls') return { ...gate({ enabled: body.enabled, active: body.enabled }), message: body.enabled ? '局域网门已开启，手机现在可以扫码配对' : '局域网门已关闭，手机直连不可用' }
    return {}
  })
  const w = mount(PairingSection)
  await flushPromises()
  return w
}
const checkbox = w => w.get('input[type="checkbox"]')

describe('设置 · 手机连接 · 局域网门开关', () => {
  beforeEach(() => { api.mockReset() })

  it('读回当前状态：关着就不勾，端口说明可见', async () => {
    const w = await show({ enabled: false, active: false, port: 45679 })
    expect(checkbox(w).element.checked).toBe(false)
    expect(w.text()).toContain('0.0.0.0:45679')
    expect(w.text()).toContain('已关闭')
  })

  it('勾上即 POST {enabled:true}，提示并按返回的实况落位', async () => {
    const w = await show()
    await checkbox(w).setValue(true)
    await flushPromises()
    expect(api).toHaveBeenCalledWith('POST', '/api/pair/tls', { enabled: true })
    expect(checkbox(w).element.checked).toBe(true)
    expect(toast).toHaveBeenCalledWith('局域网门已开启，手机现在可以扫码配对')
  })

  it('切换失败要回读实况：界面不能停在没生效的勾选上', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/pair/tls') return gate({ enabled: false })
      if (method === 'POST' && url === '/api/pair/tls') throw new Error('挂门失败')
      return {}
    })
    // 不能走 show()：它会把这里的 mock 实现整个盖掉（POST 就不抛了）。
    const w = mount(PairingSection)
    await flushPromises()
    await checkbox(w).setValue(true)
    await flushPromises()
    expect(checkbox(w).element.checked).toBe(false)
    // 报错要带后端的原文（「挂门失败」），不要吞成一句笼统的「切换失败」
    expect(toast).toHaveBeenCalledWith('挂门失败', true)
  })
})
