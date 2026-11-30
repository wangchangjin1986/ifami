const app = getApp()

const FREQ_LABEL = { daily: '每天', weekdays: '工作日' }

function decodeQueryText(v, fallback = '') {
  let s = v || fallback
  for (let i = 0; i < 2; i++) {
    if (!/%[0-9a-fA-F]{2}/.test(s)) break
    try {
      const decoded = decodeURIComponent(s)
      if (decoded === s) break
      s = decoded
    } catch (e) {
      break
    }
  }
  return s
}

function goalLabel(goalType, goalValue) {
  if (goalType === 'count') return (goalValue || 0) + ' 个'
  if (!['timer','count'].includes(goalType)) return '已停用'
  return (goalValue || 0) + ' 分钟'
}

function freqLabel(freq, weeklyTarget) {
  if (freq === 'weekly') return '每周 ' + (weeklyTarget || 'N') + ' 次'
  return FREQ_LABEL[freq] || freq || '每天'
}

function amountLabel(goalType, payload) {
  payload = payload || {}
  if (goalType === 'count') return (payload.count || 0) + ' 个'
  if (goalType === 'timer') return Math.round((payload.seconds || 0) / 60) + ' 分钟'
  return '—'
}

function timeLabel(s) {
  if (!s) return '未知时间'
  const d = new Date(s)
  if (Number.isNaN(d.getTime())) return s.slice(0, 16)
  const now = new Date()
  const today = now.toISOString().slice(0, 10)
  const date = d.toISOString().slice(0, 10)
  const hm = d.toTimeString().slice(0, 5)
  if (date === today) return '今天 ' + hm
  return date.slice(5).replace('-', '/') + ' ' + hm
}

Page({
  data: {
    loading: true,
    task: null,
    taskId: '',
    title: '打卡任务详情',
    childName: '',
    ownerName: '',
    goalLabel: '',
    freqLabel: '',
    remindLabel: '未设置',
    checkins: [],
    canManage: false,
    legacy:false, unavailable:false, loadError:false
  },

  onLoad(options = {}) {
    this.setData({taskId:options.task_id || '',task:null,title:'打卡任务详情',canManage:false})
    return this.refresh()
  },

  refresh() {
    const fid = app.globalData.familyId
    if (!fid || !this.data.taskId) {
      this.setData({loading:false,unavailable:true})
      return Promise.resolve()
    }
    this.setData({loading:true,loadError:false})
    return Promise.all([
      app.request(`/v1/families/${fid}/members`),
      app.request(`/v1/tasks/${this.data.taskId}/checkins`),
      app.request('/v1/tasks')
    ])
      .then(([members, checkins, tasks]) => {
        const task = (tasks || []).find((t) => String(t.task_id) === String(this.data.taskId))
        if (!task) { this.setData({loading:false,unavailable:true,task:null}); return }
        const legacy = !['timer','count'].includes(task.goal_type)
        this.setData({task,legacy,unavailable:false,title:legacy?(task.name || '未命名任务') + ' · 已停用':task.name,goalLabel:goalLabel(task.goal_type,task.goal_value),freqLabel:freqLabel(task.freq,task.weekly_target),remindLabel:legacy?'已停用':task.remind_time || '未设置'})
        const nameMap = {}
        const currentUserID = app.globalData.user && app.globalData.user.user_id
        this._currentMemberId = null
        ;(members || []).forEach((m) => {
          nameMap[m.member_id] = m.name || m.relation_label || ('成员' + m.member_id)
          if (m.type !== 'virtual' && currentUserID != null && String(m.user_id) === String(currentUserID)) this._currentMemberId = m.member_id
        })
        const actor = (members || []).find((m) => m.type !== 'virtual' && String(m.user_id) === String(currentUserID))
        const canManage = !!actor && (actor.is_admin === true || actor.role === 'admin')
        const rows = (checkins || []).slice().reverse().slice(0, 20).map((c) => Object.assign({}, c, {
          timeLabel: timeLabel(c.created_at),
          submitName: nameMap[c.submit_member_id] || '家人',
          amountLabel: amountLabel(task.goal_type, c.payload),
          canDelete: canManage || (this._currentMemberId != null && String(c.submit_member_id) === String(this._currentMemberId))
        }))
        this.setData({
          childName: nameMap[task.child_member_id] || '孩子',
          ownerName: nameMap[task.owner_member_id] || '—',
          checkins: rows,canManage,
          loading: false
        })
      })
      .catch((e) => {
        this.setData({ loading: false,loadError:true })
        wx.showToast({ title: e.message || '加载失败', icon: 'none' })
      })
  },

  editTask() {
    if (this.data.legacy || this.data.loading || !this.data.task || !['timer','count'].includes(this.data.task.goal_type)) return wx.showToast({title:'此任务不可编辑，请归档后另建',icon:'none'})
    if (!this.data.canManage) return wx.showToast({ title: '只有管理员可以编辑任务', icon: 'none' })
    const t = this.data.task
    wx.navigateTo({
      url: '/pages/task/index?edit=1' +
        '&task_id=' + t.task_id +
        '&name=' + encodeURIComponent(t.name || '') +
        '&goal_type=' + (t.goal_type || '') +
        '&goal_value=' + (t.goal_value || 0) +
        '&freq=' + (t.freq || 'daily') +
        '&weekly_target=' + (t.weekly_target || 0) +
        '&child_member_id=' + (t.child_member_id || 0) +
        '&owner_member_id=' + (t.owner_member_id || 0) +
        '&remind_time=' + encodeURIComponent(t.remind_time || '')
    })
  },

  pauseTask() {
    if (this.data.legacy || this.data.loading || !this.data.task || !['timer','count'].includes(this.data.task.goal_type)) return wx.showToast({title:'此任务不可编辑，请归档后另建',icon:'none'})
    if (!this.data.canManage) return wx.showToast({ title: '只有管理员可以暂停提醒', icon: 'none' })
    const t = this.data.task
    wx.showModal({
      title: '暂停提醒',
      content: '暂停后任务仍可手动打卡，但不会再按时间提醒责任人。',
      confirmText: '暂停',
      success: (r) => {
        if (!r.confirm) return
        app.request(`/v1/tasks/${t.task_id}`, {
          method: 'PATCH',
          data: {
            name: t.name,
            goal_type: t.goal_type,
            goal_value: t.goal_value,
            freq: t.freq,
            weekly_target: t.weekly_target,
            child_member_id: t.child_member_id,
            owner_member_id: t.owner_member_id,
            remind_time: ''
          }
        })
          .then(() => {
            const next = Object.assign({}, t, { remind_time: '' })
            this.setData({ task: next, remindLabel: '未设置' })
            wx.showToast({ title: '已暂停提醒', icon: 'success' })
          })
          .catch((e) => wx.showToast({ title: e.message || '暂停失败', icon: 'none' }))
      }
    })
  },

  archiveTask() {
    if (this.data.loading || this.data.unavailable || !this.data.task) return
    if (!this.data.canManage) return wx.showToast({ title: '只有管理员可以归档任务', icon: 'none' })
    const t = this.data.task
    wx.showModal({
      title: '归档任务',
      content: this.data.legacy ? `归档「${t.name || '未命名任务'}」（已停用）后，历史打卡记录仍保留。` : `归档「${t.name}」后，任务不再展示和提醒，历史打卡记录保留。`,
      confirmText: '归档',
      confirmColor: '#BF4A3C',
      success: (r) => {
        if (!r.confirm) return
        app.request(`/v1/tasks/${t.task_id}`, { method: 'DELETE' })
          .then(() => {
            wx.showToast({ title: '已归档', icon: 'success' })
            setTimeout(() => wx.navigateBack(), 600)
          })
          .catch((e) => wx.showToast({ title: e.message || '归档失败', icon: 'none' }))
      }
    })
  },

  deleteCheckin(e) {
    const id = e.currentTarget.dataset.id
    if (!id) return
    const row = (this.data.checkins || []).find((item) => String(item.checkin_id) === String(id))
    if (!this.canDeleteCheckin(row)) return wx.showToast({ title: '只能删除自己提交的打卡记录', icon: 'none' })
    wx.showModal({
      title: '删除打卡记录',
      content: '删除后会影响连续天数和打卡统计，确认删除？',
      confirmText: '删除',
      confirmColor: '#BF4A3C',
      success: (r) => {
        if (!r.confirm) return
        app.request(`/v1/checkins/${id}`, { method: 'DELETE' })
          .then(() => {
            wx.showToast({ title: '已删除', icon: 'success' })
            return this.refresh()
          })
          .catch((e) => wx.showToast({ title: e.message || '删除失败', icon: 'none' }))
      }
    })
  },

  canDeleteCheckin(checkin) {
    return !!checkin && (!!app.globalData.isAdmin || (this._currentMemberId != null && String(checkin.submit_member_id) === String(this._currentMemberId)))
  },

  goBack() { wx.navigateBack() }
})
