// Numeric checkin flow. Task identity and type come from authorized server data.
const app = getApp()
const METHODS = [{ key: 'timer', label: '⏱ 计时' }, { key: 'count', label: '🔢 计数' }]
const numeric = (task) => task && ['timer', 'count'].includes(task.goal_type)
const genKey = () => Date.now() + '-' + Math.random().toString(36).slice(2)
Page({
  data: {
    taskId: '', taskName: '', title: '打卡', children: [], childIndex: 0,
    childName: '', childMemberId: 0, goalType: '', goalValue: 0, goalUnit: '',
    methods: [], methodIndex: 0, amount: '', submitting: false, done: false,
    streakDays: 0, loading: true, loadError: false, unavailable: false
  },
  onLoad(options = {}) {
    this.setData({ taskId: options.task_id || '' })
    return this.loadChildrenAndTasks()
  },
  loadChildrenAndTasks() {
    const fid = app.globalData.familyId
    if (!fid || !this.data.taskId) {
      this.setData({ loading: false, unavailable: true })
      return Promise.resolve()
    }
    this.setData({ loading: true, loadError: false })
    return Promise.all([app.request(`/v1/families/${fid}/members`), app.request('/v1/tasks')])
      .then(([members, tasks]) => {
        this._tasks = (tasks || []).filter(numeric)
        const task = (tasks || []).find((t) => String(t.task_id) === String(this.data.taskId))
        if (!numeric(task)) {
          this.setData({ loading: false, unavailable: true, methods: [], title: '任务不可用' })
          return
        }
        const children = (members || []).filter((m) => m.type === 'virtual')
          .map((m) => ({ member_id: m.member_id, name: m.name || m.relation_label || '孩子' }))
        const childIndex = Math.max(0, children.findIndex((c) => String(c.member_id) === String(task.child_member_id)))
        this.setData({ children, childIndex, loading: false, unavailable: false })
        this.applyTask(task, children.find((c) => String(c.member_id) === String(task.child_member_id)))
      })
      .catch((e) => {
        this.setData({ loading: false, loadError: true })
        if (e.code !== 4001) wx.showToast({ title: e.message || '任务加载失败', icon: 'none' })
      })
  },
  applyTask(task, child) {
    this.setData({ taskId: task.task_id, taskName: task.name,
      title: task.name + ' ' + task.goal_value + (task.goal_type === 'count' ? ' 个' : ' 分钟'),
      childMemberId: task.child_member_id, childName: child && child.name || '孩子',
      goalType: task.goal_type, goalValue: task.goal_value,
      goalUnit: task.goal_type === 'count' ? '个' : '分钟',
      methods: METHODS.filter((m) => m.key === task.goal_type), methodIndex: 0, amount: '' })
  },
  selectMethod(e) {
    if (this.data.submitting || this.data.unavailable || this.data.loading) return
    const i = Number(e.currentTarget.dataset.i)
    const method = this.data.methods[i]
    if (method) this.setData({ methodIndex: i, goalUnit: method.key === 'count' ? '个' : '分钟' })
  },
  selectChild(e) {
    if (this.data.submitting || this.data.unavailable || this.data.loading) return
    const idx = Number(e.currentTarget.dataset.i)
    const child = this.data.children[idx]
    if (!child) return
    const task = (this._tasks || []).find((t) => String(t.child_member_id) === String(child.member_id) && t.name === this.data.taskName)
    if (!task) return wx.showToast({ title: child.name + ' 暂无同名数字任务', icon: 'none' })
    this.setData({ childIndex: idx })
    this.applyTask(task, child)
  },
  submit() {
    if (this.data.submitting || this.data.loading || this.data.loadError || this.data.unavailable) return
    const method = this.data.methods[this.data.methodIndex]
    if (!method) return
    const n = parseInt(this.data.amount, 10)
    if (!n || n <= 0) return wx.showToast({ title: '请输入本次' + this.data.goalUnit + '数', icon: 'none' })
    return this.submitPayload(method.key === 'count' ? { count: n } : { seconds: n * 60 })
  },
  submitPayload(payload) {
    if (this.data.submitting || this.data.loading || this.data.loadError || this.data.unavailable || !['timer', 'count'].includes(this.data.goalType)) return
    const signature = JSON.stringify([this.data.taskId, payload])
    if (!this._pendingKey || signature !== this._pendingSignature) {
      this._pendingKey = genKey(); this._pendingSignature = signature
    }
    this.setData({ submitting: true })
    wx.showLoading({ title: '保存中…', mask: true })
    return app.request(`/v1/tasks/${this.data.taskId}/checkins`, {
      method: 'POST', data: { payload, submit_member_id: 0 }, header: { 'Idempotency-Key': this._pendingKey }
    }).then((r) => {
      wx.hideLoading(); this._pendingKey = ''
      this.syncPreviousPage()
      this.setData({ submitting: false, done: true, streakDays: r.streak_days || 0 })
      wx.showToast({ title: '已保存', icon: 'success' })
    }).catch((e) => {
      wx.hideLoading(); this.setData({ submitting: false })
      if (e.code === 4001) { app.logout(); wx.navigateBack() }
      else wx.showToast({ title: e.message || '提交失败', icon: 'none' })
    })
  },
  syncPreviousPage() {
    const pages = getCurrentPages(); const prev = pages[pages.length - 2]
    if (prev && typeof prev.markTaskChecked === 'function') prev.markTaskChecked(this.data.taskId)
  },
  more() { this.setData({ done: false, amount: '' }) },
  finish() { wx.navigateBack() },
  goBack() { wx.navigateBack() }
})
