// 手机端审批卡：授权卡三键提交、问答卡按 optionId 回传——与桌面同一组接口。
import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

const apiMock = vi.hoisted(() => vi.fn())
vi.mock('../src/api.js', () => ({ api: apiMock }))
vi.mock('../src/store.js', () => ({ store: { loggedIn: true }, toast: vi.fn() }))

import MobileApprovalCard from '../src/mobile/MobileApprovalCard.vue'

const authCard = {
  id: 7, tool: 'exec', summary: '执行命令 ls', detail: 'ls -la', source: 'acp', threadId: 't1',
}
const questionCard = {
  id: 8, tool: 'ask', summary: '选一个方案', kind: 'question', source: 'acp', threadId: 't1',
  options: [{ id: 'a', name: '方案 A' }, { id: 'b', name: '方案 B' }],
}

describe('手机端审批卡', () => {
  beforeEach(() => apiMock.mockReset().mockResolvedValue({ message: '已批准' }))

  it('授权卡：批准提交 {approve:true}，拒绝提交 {approve:false}', async () => {
    const w = mount(MobileApprovalCard, { props: { item: authCard } })
    expect(w.text()).toContain('执行命令 ls')
    expect(w.text()).toContain('ls -la')

    await w.get('.m-approval-acts .m-btn.primary').trigger('click')
    await flushPromises()
    expect(apiMock).toHaveBeenCalledWith('POST', '/api/approvals/7', { approve: true, remember: false })

    await w.findAll('.m-approval-acts .m-btn')[0].trigger('click') // 拒绝
    await flushPromises()
    expect(apiMock).toHaveBeenCalledWith('POST', '/api/approvals/7', { approve: false, remember: false })
    w.unmount()
  })

  it('问答卡：点选项把 optionId 原样回传', async () => {
    const w = mount(MobileApprovalCard, { props: { item: questionCard } })
    const opts = w.findAll('.m-approval-acts .m-btn')
    expect(opts).toHaveLength(2)
    await opts[1].trigger('click')
    await flushPromises()
    expect(apiMock).toHaveBeenCalledWith('POST', '/api/approvals/8', { choose: 'b' })
    w.unmount()
  })

  it('跨会话清单里标出来自哪条会话', () => {
    const w = mount(MobileApprovalCard, { props: { item: { ...authCard, threadTitle: '部署脚本' }, showFrom: true } })
    expect(w.text()).toContain('部署脚本')
    w.unmount()
  })
})
