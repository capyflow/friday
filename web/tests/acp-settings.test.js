import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import AcpSection from '../src/components/settings/AcpSection.vue'
import { api } from '../src/api.js'
import { store } from '../src/store.js'

vi.mock('../src/api.js', () => ({ api: vi.fn() }))

const CATALOG = {
  catalog: [
    {
      id: 'codex', name: 'Codex（OpenAI）', installed: true, featured: true,
      path: '/opt/homebrew/bin/codex', check: 'codex',
      template: { name: 'codex', command: 'npx', args: ['-y', '@agentclientprotocol/codex-acp'] },
    },
    {
      id: 'opencode', name: 'opencode', installed: true, featured: true,
      path: '/Users/u/.opencode/bin/opencode', check: 'opencode',
      template: { name: 'opencode', command: 'opencode', args: ['acp'] },
    },
  ],
}
let wrapper

beforeEach(() => {
  api.mockReset().mockImplementation(async (method, url) => {
    if (method === 'GET' && url === '/api/acp/config') return { acp: { enabled: false, agents: [] } }
    if (method === 'GET' && url === '/api/acp/catalog') return CATALOG
    return { message: '已保存' }
  })
})
afterEach(() => { wrapper?.unmount(); wrapper = null })

async function show() {
  wrapper = mount(AcpSection)
  await flushPromises()
}

// 列表行 → 原地展开：三个操作与全部字段都在展开区里，列表只留名称/命令/登录态。
async function openDetail(name) {
  const row = wrapper.findAll('.acp-agent').find(r => r.text().includes(name))
  // 已经展开的（安装/新增后默认展开）不要再点一下，否则会收起来。
  if (!row.find('.acp-agent-detail').exists()) {
    await row.get('.acp-agent-row').trigger('click')
    await flushPromises()
  }
  return row
}

describe('设置 → 智能体', () => {
  it('升级后保存沿用新启动路径、参数和版本，保留自定义环境', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { agents: [{
        name: 'binary', command: '/old/agent', args: ['--old'], version: '1.0.0', env: { CUSTOM: 'kept' },
      }] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [{
        id: 'binary', name: 'Binary', installed: true, registered: true, updateAvailable: true,
      }] }
      if (method === 'POST' && url === '/api/acp/install') return { agent: {
        name: 'binary', command: '/new/agent', args: ['--new'], version: '2.0.0',
      } }
      return { message: '已保存' }
    })
    await show()
    await wrapper.findAll('button').find(b => b.text() === '一键升级').trigger('click')
    await flushPromises()
    await wrapper.findAll('button').find(b => b.text().includes('保存')).trigger('click')
    await flushPromises()
    const saved = api.mock.calls.find(([method, url]) => method === 'POST' && url === '/api/acp/config')[2]
    expect(saved.acp.agents[0]).toMatchObject({
      command: '/new/agent', args: ['--new'], version: '2.0.0', env: { CUSTOM: 'kept' },
    })
  })

  it('安装失败展示命令输出，便于定位 PATH / 权限问题', async () => {
    const installErr = new Error('安装命令失败: exit status 127（输出见下）')
    installErr.output = 'sh: npm: command not found'
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { enabled: false, agents: [] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [{
        id: 'codex', name: 'Codex（OpenAI）', installed: false, featured: true,
        check: 'codex', template: { name: 'codex', command: 'npx', args: ['-y', '@agentclientprotocol/codex-acp'] },
      }] }
      if (method === 'POST' && url === '/api/acp/install') return Promise.reject(installErr)
      return { message: '已保存' }
    })
    await show()
    await wrapper.findAll('button').find(b => b.text().includes('一键安装')).trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('安装失败')
    expect(wrapper.get('[aria-label="安装命令输出"]').text()).toContain('npm: command not found')
  })

  it('目录模板：npx 适配器保留启动器，CLI 模板回填绝对路径', async () => {
    await show()
    const cards = wrapper.findAll('.acp-cat-card')
    const add = name => cards.find(c => c.text().includes(name)).find('button')
    await add('Codex').trigger('click')
    await flushPromises()
    await add('opencode').trigger('click')
    await flushPromises()

    const rows = wrapper.findAll('.acp-agent')
    expect(rows).toHaveLength(2)
    // 启动命令在详情页的第二列；codex 的 args 是适配器参数，不能被替换成 codex 二进制
    let detail = await openDetail('codex')
    expect(detail.findAll('input')[1].element.value).toBe('npx')
    await wrapper.get('.acp-agent-row').trigger('click')
    detail = await openDetail('opencode')
    expect(detail.findAll('input')[1].element.value).toBe('/Users/u/.opencode/bin/opencode')
  })

  // 门面默认全开（白名单为空 = 全部工具），设置里不再露这块面板。
  it('工具门面面板默认隐藏', async () => {
    await show()
    expect(wrapper.find('.acp-facade').exists()).toBe(false)
  })

  // 徽章先给本地快查的答案，再由后台逐台问一次 CLI（mode=safe，不调 authenticate）。
  it('进页面后按顺序用 safe 模式问每台 agent', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { agents: [
        { name: 'codex', command: 'npx' },
        { name: 'gemini', command: 'gemini' },
      ] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [] }
      if (method === 'GET' && url.includes('mode=safe')) return { status: {
        agent: 'x', state: 'logged_in', message: '已登录：agent 能正常建立会话', methods: [],
      } }
      if (method === 'GET' && url.includes('quick=1')) return { status: {
        agent: 'x', state: 'unknown', message: '本地没有可判定的凭据或变量', methods: [],
      } }
      return { message: '已保存' }
    })
    await show()
    await flushPromises()
    await flushPromises()
    const safeCalls = api.mock.calls.filter(([m, u]) => m === 'GET' && u.includes('mode=safe'))
    // 一台一台问，不并发拉起八个进程
    expect(safeCalls.map(c => c[1])).toEqual([
      '/api/acp/auth?agent=codex&mode=safe',
      '/api/acp/auth?agent=gemini&mode=safe',
    ])
    // 问到的结论替换掉快查的「未检测」
    expect(wrapper.findAll('.acp-auth-badge').map(b => b.text())).toEqual(['已登录', '已登录'])
  })

  it('列表只露短事实与登录态，点开详情才有字段与三个操作', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { agents: [{
        name: 'codex', command: 'npx', args: ['-y', '@agentclientprotocol/codex-acp'],
        workspace: '~/projects', enabled: false, version: '2.3.0',
      }] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [] }
      return { message: '已保存' }
    })
    await show()
    const row = wrapper.get('.acp-agent')
    // 列表行：名称/停用/版本/启动命令摘要 + 登录态徽章，没有输入框也没有操作按钮
    expect(row.text()).toContain('codex')
    expect(row.text()).toContain('已停用')
    expect(row.text()).toContain('v2.3.0')
    // 行内不再摊启动命令（那是展开区的字段）：命令摘要信息量最低却占最宽。
    expect(row.find('.acp-agent-sum').exists()).toBe(false)
    expect(row.get('.acp-plate-ver').text()).toBe('v2.3.0')
    expect(row.findAll('input')).toHaveLength(0)
    expect(row.find('.pm-acts').exists()).toBe(false)
    // 本地查不出结论时如实说「未检测」，不能显示成「未登录」
    expect(row.get('.acp-auth-badge').text()).toBe('未检测')

    const detail = await openDetail('codex')
    expect(detail.findAll('.acp-agent-acts button').map(b => b.text())).toEqual(['认证', '测试', '移出清单'])
    expect(detail.find('.acp-agent-body').exists()).toBe(true)
    // 工作目录不在详情页上填（每个对话建 thread 时自己选）
    expect(detail.text()).not.toContain('预填工作目录')

    await wrapper.get('.acp-agent-row').trigger('click')
    await wrapper.findAll('button').find(b => b.text().includes('保存')).trigger('click')
    await flushPromises()
    const saved = api.mock.calls.find(([method, url]) => method === 'POST' && url === '/api/acp/config')[2]
    expect(saved.acp.agents[0]).toMatchObject({ name: 'codex', workspace: '~/projects', enabled: false })
  })

  it('没有版本戳的本机二进制显示实测版本，并标注不是安装戳', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { agents: [{
        name: 'opencode', command: '/opt/homebrew/bin/opencode', args: ['acp'],
        materializedPath: '', detectedVersion: '1.18.20',
      }] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [] }
      return { message: '已保存' }
    })
    await show()
    const row = wrapper.get('.acp-agent')
    // 版本号来自探测，不是安装登记戳：照样显示，但带「实测」小标
    expect(row.get('.acp-plate-ver').text()).toBe('v1.18.20实测')
    expect(row.find('.acp-ver-probe').exists()).toBe(true)
    // 探测出来的版本不算「已是最新」：没有安装流程就没有升级判定
    expect(row.find('.acp-plate-latest').exists()).toBe(false)
    // 保存时只回传可写字段，探测值不回传
    await openDetail('opencode')
    await wrapper.findAll('button').find(b => b.text().includes('保存')).trigger('click')
    await flushPromises()
    const saved = api.mock.calls.find(([method, url]) => method === 'POST' && url === '/api/acp/config')[2]
    expect(saved.acp.agents[0].version).toBe('')
    expect(saved.acp.agents[0].detectedVersion).toBeUndefined()
  })

  it('目录默认只列精选与已在清单的条目，其余折进「显示全部」', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { agents: [
        { name: 'codex', command: 'npx', args: ['-y', 'x'], version: '2.3.0' },
      ] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [
        { id: 'codex', name: 'Codex', featured: true, installed: true, registered: true, template: { name: 'codex' } },
        { id: 'qoder', name: 'Qoder', featured: true, installed: false, registered: false, template: { name: 'qoder' } },
        { id: 'cline', name: 'Cline', featured: false, installed: false, registered: false, template: { name: 'cline' } },
        { id: 'cursor', name: 'Cursor', featured: false, installed: true, registered: false, template: { name: 'cursor' } },
        { id: 'minimax-code', name: 'MiniMax Code', featured: true, installed: false, registered: false, template: { name: 'minimax-code' } },
      ] }
      return { message: '已保存' }
    })
    await show()
    const names = () => wrapper.findAll('.acp-cat-card').map(x => x.text())
    // 精选（含未安装的 qoder / minimax-code）照常展示
    expect(names().some(t => t.includes('Qoder'))).toBe(true)
    expect(names().some(t => t.includes('MiniMax Code'))).toBe(true)
    // 名单外的一律折起：即便本机装了（cursor），也不出现在默认视图里
    expect(names().some(t => t.includes('Cline'))).toBe(false)
    expect(names().some(t => t.includes('Cursor'))).toBe(false)
    expect(wrapper.text()).toContain('折起 2 条未接入的 agent')

    // 点「显示全部」把折起的放出来，再点回精选
    await wrapper.findAll('button').find(b => b.text().startsWith('显示全部')).trigger('click')
    await flushPromises()
    expect(names().some(t => t.includes('Cline'))).toBe(true)
    expect(names().some(t => t.includes('Cursor'))).toBe(true)
    await wrapper.findAll('button').find(b => b.text() === '只看精选').trigger('click')
    await flushPromises()
    expect(names().some(t => t.includes('Cline'))).toBe(false)
  })

  it('新增与「添加到清单」后直接展开那一行', async () => {
    await show()
    await wrapper.findAll('button').find(b => b.text().includes('+ 添加 agent')).trigger('click')
    await flushPromises()
    expect(wrapper.findAll('.acp-agent')[0].find('.acp-agent-detail').exists()).toBe(true)
    await wrapper.get('.acp-agent-row').trigger('click')
    expect(wrapper.find('.acp-agent-detail').exists()).toBe(false)

    const cards = wrapper.findAll('.acp-cat-card')
    await cards.find(c => c.text().includes('Codex')).find('button').trigger('click')
    await flushPromises()
    expect(wrapper.findAll('.acp-agent')).toHaveLength(2)
    // 只有新加的那台是展开的
    expect(wrapper.findAll('.acp-agent')[1].find('.acp-agent-detail').exists()).toBe(true)
    expect(wrapper.findAll('.acp-agent')[0].find('.acp-agent-detail').exists()).toBe(false)
  })
})

describe('内置 friday 条目', () => {
  it('不进可编辑清单，改为一句说明；保存时也不回传它', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { enabled: true, agents: [
        { name: 'friday', command: '', builtin: true },
        { name: 'codex', command: 'npx', args: ['-y', 'x'] },
      ] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [] }
      return { message: '已保存' }
    })
    await show()
    const rows = wrapper.findAll('.acp-agent')
    expect(rows).toHaveLength(1) // 只有可编辑的那台（内置那条 command 为空，摊开就是一片空框）
    expect(rows[0].text()).toContain('codex')
    expect(wrapper.get('.acp-builtin-hint').text()).toContain('friday（内置）')
    await wrapper.findAll('button').find(b => b.text().includes('保存')).trigger('click')
    await flushPromises()
    const saved = api.mock.calls.find(([method, url]) => method === 'POST' && url === '/api/acp/config')[2]
    expect(saved.acp.agents.map(a => a.name)).toEqual(['codex'])
  })
})

describe('升级徽标的版本号', () => {
  // 场景（2026-11-06 实测）：官方注册表已到 2.180.0，但 npm 缓存还停在 2.179.2，
  // 徽标一度显示「可升级（v2.179.3 → v2.179.2）」——高版本向低版本升级。
  // 后端已让 latestVersion 与 updateAvailable 同源，前端再兜一层：目标版本
  // 不严格高于当前版本就不画箭头。
  const catWith = (c) => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { enabled: true, agents: [
        { name: 'codebuddy-code', command: 'npx', args: ['-y', '@tencent-ai/codebuddy-code@2.179.3'], version: '2.179.3' },
      ] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [c] }
      return { message: '已保存' }
    })
  }

  it('目标版本低于当前版本时不显示降级箭头', async () => {
    catWith({
      id: 'codebuddy-code', name: 'Codebuddy Code', version: '2.180.0',
      latestVersion: '2.179.2', registered: true, updateAvailable: true,
      template: { name: 'codebuddy-code', command: 'npx' },
    })
    await show()
    const badge = wrapper.get('.acp-cat-badge')
    expect(badge.text()).toContain('可升级')
    expect(badge.text()).not.toContain('→')
  })

  it('目标版本等于当前版本时不显示箭头', async () => {
    catWith({
      id: 'codebuddy-code', name: 'Codebuddy Code', version: '2.179.3',
      latestVersion: '2.179.3', registered: true, updateAvailable: true,
      template: { name: 'codebuddy-code', command: 'npx' },
    })
    await show()
    expect(wrapper.get('.acp-cat-badge').text()).toContain('可升级')
    expect(wrapper.get('.acp-cat-badge').text()).not.toContain('→')
  })

  it('目标版本确实更高时正常显示 v旧 → v新', async () => {
    catWith({
      id: 'codebuddy-code', name: 'Codebuddy Code', version: '2.180.0',
      latestVersion: '2.180.0', registered: true, updateAvailable: true,
      template: { name: 'codebuddy-code', command: 'npx' },
    })
    await show()
    const badge = wrapper.get('.acp-cat-badge')
    expect(badge.text()).toContain('可升级')
    expect(badge.text()).toContain('v2.179.3 → v2.180.0')
  })
})
// ---------- 认证面板 ----------

// agent 装好之后能不能干活取决于它自己的登录态。这块要做成「可主动查 + 可就地做」，
// 不能只等「测试」失败时在报错末尾附一句指引。
describe('设置 → 智能体 → 认证', () => {
  const AUTH_STATUS = {
    status: {
      agent: 'codex', state: 'logged_out', message: '未登录：not logged in',
      hint: '在终端运行 codex login 完成 ChatGPT 登录', command: 'codex login',
      creds: [],
      methods: [{
        id: 'key', name: 'API Key', type: 'env_var',
        vars: [{ name: 'OPENAI_API_KEY', secret: true }],
      }],
    },
  }

  beforeEach(() => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') {
        return { acp: { enabled: false, agents: [
          { name: 'codex', command: 'npx', args: ['-y', '@agentclientprotocol/codex-acp'] },
        ] } }
      }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [] }
      if (method === 'GET' && url.startsWith('/api/acp/auth?agent=')) return AUTH_STATUS
      if (method === 'POST' && url === '/api/acp/auth') {
        return { result: { state: 'logged_in', message: '认证成功：API Key' } }
      }
      return { message: '已保存' }
    })
  })

  async function openAuthPanel() {
    await show()
    // 三个操作在详情页里：先点开列表行，再点「认证」做一次完整检测。
    await wrapper.get('.acp-agent-row').trigger('click')
    await flushPromises()
    await wrapper.findAll('.acp-agent-acts button').find(b => b.text() === '认证').trigger('click')
    await flushPromises()
    return wrapper.get('.acp-auth')
  }

  it('点「认证」展开面板：给出登录态、登录指引与可执行的命令', async () => {
    const panel = await openAuthPanel()
    expect(panel.text()).toContain('未登录')
    expect(panel.text()).toContain('codex login')
    expect(panel.text()).toContain('在终端运行 codex login')
    // 列表行上也有同一份状态的徽章（不用点开详情就能看见登录态）
    expect(wrapper.findAll('.acp-auth-badge')[0].text()).toBe('未登录')
  })

  // 装完 agent 到登录之间不能有空档：直接打开详情页，登录入口就在眼前。
  it('安装完成后直接打开那台 agent 的详情页', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { enabled: false, agents: [] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [{
        id: 'codex', name: 'Codex（OpenAI）', installed: false, check: 'codex', featured: true,
        template: { name: 'codex', command: 'npx', args: ['-y', '-p', '@agentclientprotocol/codex-acp', 'codex-acp'] },
      }] }
      if (method === 'POST' && url === '/api/acp/install') return { message: '安装完成', agent: {
        name: 'codex', command: 'npx', args: ['-y', '-p', '@agentclientprotocol/codex-acp', 'codex-acp'],
      } }
      if (method === 'GET' && url.startsWith('/api/acp/auth?agent=')) return { status: {
        agent: 'codex', state: 'logged_out', message: '未登录',
        hint: '在终端运行 codex login', command: 'codex login', methods: [],
      } }
      return { message: '已保存' }
    })
    await show()
    await wrapper.findAll('button').find(b => b.text().includes('一键安装')).trigger('click')
    await flushPromises()
    const detail = wrapper.get('.acp-agent-detail')
    expect(detail.findAll('input')[1].element.value).toBe('npx')
    expect(detail.findAll('.acp-agent-acts button').map(b => b.text())).toContain('认证')
    // 列表行被高亮，指过去就是刚装的那台
    expect(wrapper.get('.acp-agent').classes()).toContain('acp-agent-focus')
  })

  it('env_var 型：填了密钥点「保存并认证」，变量交给后端落盘', async () => {
    const panel = await openAuthPanel()
    await panel.get('.acp-auth-vars input').setValue('sk-test')
    await panel.findAll('.acp-auth-acts button').find(b => b.text() === '保存并认证').trigger('click')
    await flushPromises()
    const call = api.mock.calls.find(([method, url]) => method === 'POST' && url === '/api/acp/auth')
    expect(call[2]).toMatchObject({
      name: 'codex', methodId: 'key', vars: { OPENAI_API_KEY: 'sk-test' },
    })
  })

  // codebuddy 这类 agent 不声明 env_var 认证方式，只认环境变量/CLI 登录：
  // 面板必须给出推荐变量的输入框，否则人根本没有地方填凭据。
  it('推荐的环境变量能直接填进这台 agent（codebuddy 这类）', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { enabled: false, agents: [
        { name: 'codebuddy-code', command: 'npx' },
      ] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [] }
      if (method === 'GET' && url.startsWith('/api/acp/auth?agent=')) return { status: {
        agent: 'codebuddy-code', state: 'unknown', message: 'agent 没有回应认证请求',
        hint: '网页端登录不算 CLI 的凭据', command: 'codebuddy',
        suggestedVars: ['CODEBUDDY_API_KEY', 'CODEBUDDY_AUTH_TOKEN'],
        methods: [],
      } }
      if (method === 'POST' && url === '/api/acp/auth') return { result: { state: 'logged_in', message: '凭据已保存' } }
      return { message: '已保存' }
    })
    await show()
    const detail = await openDetail('codebuddy-code')
    await detail.findAll('.acp-agent-acts button').find(b => b.text() === '认证').trigger('click')
    await flushPromises()
    const inputs = wrapper.findAll('.acp-auth-vars input')
    expect(inputs).toHaveLength(2)
    await inputs[0].setValue('cb-xxxx')
    await wrapper.findAll('.acp-auth-acts button').find(b => b.text() === '保存凭据').trigger('click')
    await flushPromises()
    const call = api.mock.calls.find(([m, u]) => m === 'POST' && u === '/api/acp/auth')
    expect(call[2]).toMatchObject({
      name: 'codebuddy-code', methodId: '', vars: { CODEBUDDY_API_KEY: 'cb-xxxx' },
    })
  })

  // codebuddy 的登录要两步：起交互界面，再敲 /login（参数形式不认斜杠命令）。
  it('「在终端里登录」把命令与后续斜杠命令一起送进终端', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { enabled: false, agents: [
        { name: 'codebuddy-code', command: 'npx' },
      ] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [] }
      if (method === 'GET' && url.startsWith('/api/acp/auth?agent=')) return { status: {
        agent: 'codebuddy-code', state: 'logged_out', message: '未登录：Authentication required',
        hint: '网页版的登录态不与 CLI 共享', command: 'codebuddy', follow: ['/login'],
        suggestedVars: ['CODEBUDDY_API_KEY'], methods: [],
      } }
      return { message: '已保存' }
    })
    await show()
    const detail = await openDetail('codebuddy-code')
    await detail.findAll('.acp-agent-acts button').find(b => b.text() === '认证').trigger('click')
    await flushPromises()
    await wrapper.findAll('.acp-auth-cmd button').find(b => b.text() === '在终端里登录').trigger('click')
    expect(store.terminalCommand).toBe('codebuddy\n/login')
    expect(store.view).toBe('terminal')
  })

  it('「在终端里登录」把命令交给终端页去跑', async () => {
    const panel = await openAuthPanel()
    await panel.findAll('.acp-auth-cmd button').find(b => b.text() === '在终端里登录').trigger('click')
    expect(store.terminalCommand).toBe('codex login')
    expect(store.view).toBe('terminal')
  })

  // 交互式 agent 的「由 agent 自己认证」一组不渲染：CLI 的 authenticate 语义是
  // 先登出再登录，已登录时点一次就掉线；这类只留终端与凭据两条路。
  it('交互式 agent 收起「立即认证」，只留终端与凭据入口', async () => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { enabled: false, agents: [
        { name: 'codebuddy-code', command: '/opt/homebrew/bin/codebuddy', args: ['--acp'] },
      ] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [] }
      if (method === 'GET' && url.startsWith('/api/acp/auth?agent=')) return { status: {
        agent: 'codebuddy-code', state: 'logged_in', message: '检测到登录凭据：~/x.info',
        interactive: true, command: 'codebuddy', follow: ['', '/login'],
        suggestedVars: ['CODEBUDDY_API_KEY'],
        methods: [
          { id: 'iOA', name: 'Login with iOA', type: 'agent' },
          { id: 'internal', name: 'Login with WeChat', type: 'agent' },
        ],
      } }
      return { message: '已保存' }
    })
    await show()
    const detail = await openDetail('codebuddy-code')
    await detail.findAll('.acp-agent-acts button').find(b => b.text() === '认证').trigger('click')
    await flushPromises()
    const panel = wrapper.get('.acp-auth')
    expect(panel.text()).not.toContain('Login with WeChat')
    expect(panel.findAll('button').some(b => b.text() === '立即认证')).toBe(false)
    expect(panel.text()).toContain('在终端里登录')
    expect(panel.text()).toContain('保存凭据')
  })
})

// ---------- 工具门面卡片 ----------

const FACADE = {
  status: {
    enabled: true, authDisabled: false, url: 'http://127.0.0.1:58080/mcp',
    lists: 2, calls: 3, rejects: 1,
    grants: [{ agent: 'minimax', tools: ['get_time'], expires: '2026-11-07T21:00:00+08:00' }],
    records: [
      { at: '2026-11-06T21:45:27.5+08:00', agent: 'minimax', tool: 'list_files', outcome: 'ok', detail: '12ms' },
      { at: '2026-11-06T21:44:00.0+08:00', agent: 'minimax', tool: 'write_file', outcome: 'denied', detail: '不在该会话白名单' },
    ],
  },
  tools: [
    { name: 'read_file', description: '读文件' },
    { name: 'list_files', description: '列目录' },
    { name: 'write_file', description: '写文件' },
  ],
}

// 工具门面面板默认隐藏（白名单为空 = 全部工具），这组用例先挂起；
// 把 AcpSection.vue 的 facadeVisible 改回 true 时，把 describe.skip 还原成 describe。
describe.skip('设置 → 智能体 → 工具门面', () => {
  beforeEach(() => {
    api.mockImplementation(async (method, url) => {
      if (method === 'GET' && url === '/api/acp/config') {
        // 后端回的是归一化后的值：白名单为空 = 全部工具（默认形态）。
        return { acp: { enabled: false,
          facade: { enabled: true, disableAuth: false, tools: [] },
          agents: [{ name: 'minimax', command: 'minimax-acp' }] } }
      }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [] }
      if (method === 'GET' && url === '/api/acp/facade') return FACADE
      return { message: '已保存' }
    })
  })

  function facadeBox(name) {
    const card = wrapper.get('.acp-facade')
    return card.findAll('label').find(l => l.text().startsWith(name))
  }

  it('渲染状态行、调用记录（最新在前、结果中文化）与可勾选工具目录', async () => {
    await show()
    const status = wrapper.get('.acp-facade-status')
    expect(status.text()).toContain('http://127.0.0.1:58080/mcp')
    expect(status.text()).toContain('调用 3 次')
    expect(status.text()).toContain('活授权：minimax')
    const rows = wrapper.findAll('.acp-facade-records tbody tr')
    expect(rows).toHaveLength(2)
    expect(rows[0].text()).toContain('成功')
    expect(rows[1].text()).toContain('拒绝')
    expect(rows[1].text()).toContain('minimax')
  })

  it('默认全部工具：目录里的每一项都勾上（白名单为空 = 不过滤）', async () => {
    await show()
    for (const name of ['read_file', 'list_files', 'write_file']) {
      expect(facadeBox(name).find('input').element.checked).toBe(true)
    }
  })

  it('取消一个工具 → 展开成全量减一的白名单；agent 卡片勾选落到 allowedFacadeTools', async () => {
    await show()
    await facadeBox('write_file').find('input').setValue(false)
    // 逐 agent 白名单在详情页里，先点开那台 agent。
    const detail = await openDetail('minimax')
    const agentBox = detail.findAll('label').find(l => l.text() === 'read_file')
    await agentBox.find('input').setValue(true)

    const saved = await saveAndCapture()
    expect(saved.acp.facade.tools).toEqual(['read_file', 'list_files'])
    expect(saved.acp.agents[0].allowedFacadeTools).toEqual(['read_file'])
    expect(saved.acp.facade.disableAuth).toBe(false)
  })

  it('全部取消 = 空数组（后端按"全部工具"解释）', async () => {
    await show()
    for (const name of ['read_file', 'list_files', 'write_file']) {
      await facadeBox(name).find('input').setValue(false)
    }
    const saved = await saveAndCapture()
    expect(saved.acp.facade.tools).toEqual([])
  })

  async function saveAndCapture() {
    await wrapper.findAll('button').find(b => b.text().includes('保存')).trigger('click')
    await flushPromises()
    return api.mock.calls.find(([method, url]) => method === 'POST' && url === '/api/acp/config')[2]
  }
})

describe('更新中的反馈', () => {
  // 场景（2026-12-04 实测）：连点几台「更新」，只有最后一台变灰、文案还是「更新」，
  // 看着像什么都没发生。后端安装是全局串行的（acpUpdateMu），所以队首才是「更新中…」，
  // 排在后面的在等锁，要说成「排队中…」。
  it('连点两台：队首更新中、后面排队中且都禁用；队首完成后轮到下一台', async () => {
    const gates = {}
    api.mockImplementation(async (method, url, body) => {
      if (method === 'GET' && url === '/api/acp/config') return { acp: { enabled: true, agents: [
        { name: 'codex', command: 'npx', args: [], version: '1.0.0', enabled: true },
        { name: 'opencode', command: 'opencode', args: [], version: '2.0.0', enabled: true },
      ] } }
      if (method === 'GET' && url === '/api/acp/catalog') return { catalog: [
        { id: 'codex', name: 'Codex', installed: true, registered: true, latestVersion: '1.1.0',
          template: { name: 'codex', command: 'npx', args: [] } },
        { id: 'opencode', name: 'opencode', installed: true, registered: true, latestVersion: '2.1.0',
          template: { name: 'opencode', command: 'opencode', args: [] } },
      ] }
      // 安装请求挂住，由测试决定何时放行——这样才看得到「进行中」的中间态。
      if (method === 'POST' && url === '/api/acp/install') {
        return new Promise(resolve => { gates[body.id] = resolve })
      }
      return { message: 'ok' }
    })
    await show()
    const btn = (name) => {
      const row = wrapper.findAll('.acp-agent').find(r => r.text().includes(name))
      return row.findAll('.acp-plate-acts button')
        .find(b => ['更新', '更新中…', '排队中…'].includes(b.text()))
    }
    expect(btn('codex').text()).toBe('更新')
    expect(btn('opencode').text()).toBe('更新')

    await btn('codex').trigger('click')
    await flushPromises()
    expect(btn('codex').text()).toBe('更新中…')
    expect(btn('codex').attributes('disabled')).toBeDefined()

    await btn('opencode').trigger('click')
    await flushPromises()
    expect(btn('codex').text()).toBe('更新中…')
    expect(btn('opencode').text()).toBe('排队中…')
    expect(btn('opencode').attributes('disabled')).toBeDefined()

    // 同一台再点一次不重复发请求
    await btn('opencode').trigger('click')
    await flushPromises()
    const installs = api.mock.calls.filter(([m, u]) => m === 'POST' && u === '/api/acp/install')
    expect(installs).toHaveLength(2)

    // 队首放行：版本到位、按钮换成「已是最新」，下一台成为队首
    gates.codex({ agent: { name: 'codex', command: 'npx', args: [], version: '1.1.0' }, message: '已升级' })
    await flushPromises()
    await flushPromises()
    expect(btn('opencode').text()).toBe('更新中…')
    expect(wrapper.text()).toContain('已是最新')

    gates.opencode({ agent: { name: 'opencode', command: 'opencode', args: [], version: '2.1.0' }, message: '已升级' })
    await flushPromises()
    await flushPromises()
    const texts = wrapper.findAll('.acp-plate-acts button').map(b => b.text())
    expect(texts).not.toContain('更新中…')
    expect(texts).not.toContain('排队中…')
  })
})
