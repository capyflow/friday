// Git 面板里 op 名与状态的中文说法。父面板（提示语）与「记录」子页都要用，
// 放一处免得两边的说法对不上。

// opLabel 把内部 op 名翻成面板上看得懂的中文。
export function opLabel(op) {
  return ({
    checkout: '切换分支',
    createBranch: '新建分支',
    stage: '暂存',
    unstage: '取消暂存',
    commit: '提交',
    deleteBranch: '删除分支',
    forceDeleteBranch: '强制删除分支',
    addWorktree: '新增 worktree',
    removeWorktree: '移除 worktree',
  })[op] || op
}

// stateLabel 翻写操作状态。
export function stateLabel(s) {
  return ({
    awaiting: '待批准',
    running: '执行中',
    ok: '成功',
    failed: '失败',
    denied: '未批准',
    error: '未执行',
  })[s] || s
}
