import { Button, Card, Form, Input, InputNumber, Radio, Select, Switch, Tabs, Typography, App, Space, Popconfirm, AutoComplete, Tooltip, TimePicker, Modal } from 'antd'
import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { settingsApi, NotifierChannelInput, NotifierType, LLMProfileInput, ModelItem, DimensionSpec, ReviewLimits, ReportKind, ReportScheduleConfig } from '../../api/settings'
import { ReloadOutlined } from '@ant-design/icons'
import { Link } from 'react-router-dom'
import dayjs from 'dayjs'

export default function SettingsPage() {
  return (
    <div>
      <Typography.Title level={3}>系统设置</Typography.Title>
      <Tabs
        items={[
          { key: 'llm', label: 'AI 模型', children: <LLMPane /> },
          { key: 'dimensions', label: '打分维度', children: <DimensionsPane /> },
          { key: 'review-limits', label: '审查范围', children: <ReviewLimitsPane /> },
          { key: 'notifications', label: '通知', children: <NotificationsPane /> },
          { key: 'scheduled-reports', label: '定时报告', children: <ScheduledReportsPane /> },
          { key: 'server', label: '服务', children: <ServerPane /> },
          { key: 'security', label: '安全', children: <SecurityPane /> },
        ]}
      />
    </div>
  )
}

type LLMFormRow = LLMProfileInput & { api_key_set?: boolean }

// ModelField 单个模型条目：可手填，也可点「拉取」从 provider 的 /models 选择。
function ModelField({ name }: { name: number }) {
  const { message } = App.useApp()
  const form = Form.useFormInstance()
  const [options, setOptions] = useState<ModelItem[]>([])
  const [loading, setLoading] = useState(false)

  const fetchModels = async () => {
    const baseUrl = form.getFieldValue(['profiles', name, 'base_url'])
    if (!baseUrl) {
      message.warning('请先填写 Base URL')
      return
    }
    const apiKey = form.getFieldValue(['profiles', name, 'api_key']) || ''
    setLoading(true)
    try {
      const models = await settingsApi.fetchModels(baseUrl, apiKey)
      setOptions(models)
      if (models.length === 0) message.info('未获取到模型，仍可手动输入')
      else message.success(`获取到 ${models.length} 个模型`)
    } catch (e: any) {
      message.error(e?.response?.data?.error || '拉取模型失败')
    } finally {
      setLoading(false)
    }
  }

  return (
    <Form.Item label="模型" required>
      <Space.Compact style={{ width: '100%' }}>
        <Form.Item
          name={[name, 'model']}
          noStyle
          rules={[{ required: true, message: '请选择或输入模型' }]}
        >
          <AutoComplete
            placeholder="deepseek-chat / gpt-4o / qwen-plus ..."
            options={options.map(m => ({ value: m.id, label: m.name && m.name !== m.id ? `${m.name} (${m.id})` : m.id }))}
            filterOption={(input, opt) => String(opt?.value ?? '').toLowerCase().includes(input.toLowerCase())}
            allowClear
          />
        </Form.Item>
        <Tooltip title="从模型服务拉取可用模型列表">
          <Button icon={<ReloadOutlined spin={loading} />} loading={loading} onClick={fetchModels}>拉取模型</Button>
        </Tooltip>
      </Space.Compact>
    </Form.Item>
  )
}

function LLMPane() {
  const qc = useQueryClient()
  const { message } = App.useApp()
  const [form] = Form.useForm<{ profiles: LLMFormRow[]; default_id: string }>()
  const { data, isLoading } = useQuery({
    queryKey: ['settings-llm'],
    queryFn: settingsApi.getLLM,
  })
  useEffect(() => {
    if (data) {
      form.setFieldsValue({
        default_id: data.default_id,
        profiles: data.profiles.map((p) => ({
          id: p.id,
          name: p.name,
          base_url: p.base_url,
          model: p.model,
          api_key: '', // 留空不修改
          api_key_set: p.api_key_set,
          temperature: p.temperature || 0.2,
          max_tokens: p.max_tokens || 4096,
          timeout_sec: p.timeout_sec || 120,
          context_window: p.context_window || 64000,
          enabled: p.enabled,
        })),
      })
    }
  }, [data, form])

  const save = useMutation({
    mutationFn: (v: { profiles: LLMFormRow[]; default_id: string }) =>
      settingsApi.updateLLM({
        default_id: v.default_id,
        profiles: v.profiles.map(({ id, name, base_url, model, api_key, temperature, max_tokens, timeout_sec, context_window, enabled }) => ({
          id, name, base_url, model, api_key, temperature, max_tokens, timeout_sec, context_window, enabled,
        })),
      }),
    onSuccess: () => {
      message.success('已保存')
      qc.invalidateQueries({ queryKey: ['settings-llm'] })
    },
  })

  const newProfile = (): LLMFormRow => ({
    id: (crypto as any).randomUUID ? (crypto as any).randomUUID() : String(Date.now()),
    name: '', base_url: '', model: '', api_key: '',
    temperature: 0.2, max_tokens: 4096, timeout_sec: 120, context_window: 64000, enabled: true,
  })

  return (
    <Card loading={isLoading}>
      <Typography.Paragraph type="secondary">
        可配置多个 OpenAI 兼容模型，并选择一个作为<b>默认模型</b>（审查时使用）。API Key 脱敏保存，留空表示不修改。
      </Typography.Paragraph>
      <Form form={form} layout="vertical" onFinish={(v) => save.mutate(v)}>
        {/* 注册 default_id 字段：仅靠 setFieldValue 写入的值不会被 onFinish 收集，必须有注册字段托管。 */}
        <Form.Item name="default_id" hidden><Input /></Form.Item>
        <Form.List name="profiles">
          {(fields, { add, remove }) => (
            <Space direction="vertical" style={{ width: '100%' }} size="middle">
              {fields.map(({ key, name }) => (
                <Card
                  key={key}
                  size="small"
                  title={
                    <Space>
                      <Form.Item name={[name, 'id']} noStyle hidden><Input /></Form.Item>
                      <Form.Item noStyle shouldUpdate>
                        {() => (
                          <Radio
                            checked={form.getFieldValue('default_id') === form.getFieldValue(['profiles', name, 'id'])}
                            onChange={() => form.setFieldValue('default_id', form.getFieldValue(['profiles', name, 'id']))}
                          >
                            默认
                          </Radio>
                        )}
                      </Form.Item>
                      <Form.Item name={[name, 'name']} noStyle>
                        <Input placeholder="模型名称（如 Qwen Heretic）" style={{ width: 240 }} variant="borderless" />
                      </Form.Item>
                    </Space>
                  }
                  extra={
                    <Space>
                      <Form.Item name={[name, 'enabled']} valuePropName="checked" noStyle>
                        <Switch checkedChildren="启用" unCheckedChildren="停用" />
                      </Form.Item>
                      <Popconfirm title="删除该模型？" onConfirm={() => remove(name)}>
                        <Button danger size="small">删除</Button>
                      </Popconfirm>
                    </Space>
                  }
                >
                  <Form.Item label="Base URL" name={[name, 'base_url']} rules={[{ required: true }]}>
                    <Input placeholder="https://api.openai.com/v1" />
                  </Form.Item>
                  <ModelField name={name} />
                  <Form.Item noStyle shouldUpdate={(p, c) =>
                    p.profiles?.[name]?.api_key_set !== c.profiles?.[name]?.api_key_set
                  }>
                    {() => (
                      <Form.Item
                        label="API Key" name={[name, 'api_key']}
                        extra={form.getFieldValue(['profiles', name, 'api_key_set'])
                          ? '已设置，留空不修改' : '尚未设置'}
                      >
                        <Input.Password autoComplete="new-password" placeholder="sk-..." />
                      </Form.Item>
                    )}
                  </Form.Item>
                  <Space style={{ width: '100%' }} size="middle" wrap>
                    <Form.Item label="Temperature" name={[name, 'temperature']}>
                      <InputNumber min={0} max={2} step={0.1} style={{ width: 130 }} />
                    </Form.Item>
                    <Form.Item label="最大 Tokens" name={[name, 'max_tokens']}>
                      <InputNumber min={256} step={256} style={{ width: 140 }} />
                    </Form.Item>
                    <Form.Item label="上下文窗口" name={[name, 'context_window']}>
                      <InputNumber min={1024} step={1024} style={{ width: 150 }} />
                    </Form.Item>
                    <Form.Item label="超时(秒)" name={[name, 'timeout_sec']}>
                      <InputNumber min={10} step={10} style={{ width: 110 }} />
                    </Form.Item>
                  </Space>
                </Card>
              ))}
              <Button onClick={() => add(newProfile())}>+ 添加模型</Button>
            </Space>
          )}
        </Form.List>
        <Button type="primary" htmlType="submit" loading={save.isPending} style={{ marginTop: 16 }}>保存</Button>
      </Form>
    </Card>
  )
}

const NOTIFIER_LABELS: Record<NotifierType, string> = {
  wecom: '企业微信',
  feishu: '飞书',
  dingtalk: '钉钉',
}

type NotifierFormRow = NotifierChannelInput & { secret_set?: boolean }

function NotificationsPane() {
  const qc = useQueryClient()
  const { message } = App.useApp()
  const [form] = Form.useForm<{ items: NotifierFormRow[] }>()
  const { data, isLoading } = useQuery({
    queryKey: ['settings-notifiers'],
    queryFn: settingsApi.getNotifiers,
  })
  useEffect(() => {
    if (data) {
      form.setFieldsValue({
        items: data.items.map((c) => ({
          type: c.type,
          webhook_url: c.webhook_url,
          secret: '', // 留空不修改
          secret_set: c.secret_set,
          enabled: c.enabled,
        })),
      })
    }
  }, [data, form])

  const save = useMutation({
    mutationFn: (rows: NotifierFormRow[]) =>
      settingsApi.updateNotifiers(
        rows.map(({ type, webhook_url, secret, enabled }) => ({ type, webhook_url, secret, enabled })),
      ),
    onSuccess: () => {
      message.success('已保存')
      qc.invalidateQueries({ queryKey: ['settings-notifiers'] })
    },
  })

  return (
    <Card loading={isLoading} style={{ maxWidth: 820 }}>
      <Typography.Paragraph type="secondary">
        审查完成后向启用的渠道推送 markdown 卡片。飞书/钉钉加签机器人需要填写「签名密钥」；企业微信群机器人通常无需 secret。
      </Typography.Paragraph>
      <Form
        form={form}
        layout="vertical"
        onFinish={(v) => save.mutate(v.items ?? [])}
      >
        <Form.List name="items">
          {(fields, { add, remove }) => (
            <Space direction="vertical" style={{ width: '100%' }} size="middle">
              {fields.map(({ key, name }) => (
                <Card key={key} size="small" title={`渠道 ${name + 1}`} extra={
                  <Popconfirm title="删除该渠道？" onConfirm={() => remove(name)}>
                    <Button danger size="small">删除</Button>
                  </Popconfirm>
                }>
                  <Form.Item
                    label="类型" name={[name, 'type']} rules={[{ required: true }]}
                    initialValue="wecom"
                  >
                    <Select style={{ width: 140 }} options={
                      (Object.keys(NOTIFIER_LABELS) as NotifierType[])
                        .map((t) => ({ value: t, label: NOTIFIER_LABELS[t] }))
                    } />
                  </Form.Item>
                  <Form.Item
                    label="Webhook 地址" name={[name, 'webhook_url']} rules={[{ required: true, type: 'url' }]}
                  >
                    <Input placeholder="https://..." />
                  </Form.Item>
                  <Form.Item noStyle shouldUpdate={(p, c) =>
                    p.items?.[name]?.secret_set !== c.items?.[name]?.secret_set
                  }>
                    {() => (
                      <Form.Item
                        label="签名密钥" name={[name, 'secret']}
                        extra={form.getFieldValue(['items', name, 'secret_set'])
                          ? '已设置，留空不修改' : '无加签可留空'}
                      >
                        <Input.Password autoComplete="new-password" placeholder="加签 secret（可选）" />
                      </Form.Item>
                    )}
                  </Form.Item>
                  <Form.Item label="启用" name={[name, 'enabled']} valuePropName="checked" initialValue={true}>
                    <Switch checkedChildren="启用" unCheckedChildren="停用" />
                  </Form.Item>
                </Card>
              ))}
              <Button onClick={() => add({ type: 'wecom', webhook_url: '', secret: '', enabled: true })}>
                + 添加渠道
              </Button>
            </Space>
          )}
        </Form.List>
        <Button type="primary" htmlType="submit" loading={save.isPending} style={{ marginTop: 16 }}>
          保存
        </Button>
      </Form>
    </Card>
  )
}

const WEEKDAY_OPTIONS = [
  { value: 1, label: '周一' },
  { value: 2, label: '周二' },
  { value: 3, label: '周三' },
  { value: 4, label: '周四' },
  { value: 5, label: '周五' },
  { value: 6, label: '周六' },
  { value: 7, label: '周日' },
]

type ReportFormValues = {
  daily: { enabled: boolean; send_at: dayjs.Dayjs }
  weekly: { enabled: boolean; send_at: dayjs.Dayjs; weekday: number }
}

function ScheduledReportsPane() {
  const qc = useQueryClient()
  const { message } = App.useApp()
  const [form] = Form.useForm<ReportFormValues>()
  const { data, isLoading } = useQuery({
    queryKey: ['settings-report-schedules'],
    queryFn: settingsApi.getReportSchedules,
  })

  const fillForm = (cfg: ReportScheduleConfig) => {
    form.setFieldsValue({
      daily: { enabled: cfg.daily.enabled, send_at: dayjs(cfg.daily.send_at, 'HH:mm') },
      weekly: {
        enabled: cfg.weekly.enabled,
        send_at: dayjs(cfg.weekly.send_at, 'HH:mm'),
        weekday: cfg.weekly.weekday,
      },
    })
  }
  useEffect(() => {
    if (data) fillForm(data)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [data, form])

  const save = useMutation({
    mutationFn: (v: ReportFormValues) =>
      settingsApi.updateReportSchedules({
        daily: {
          enabled: !!v.daily?.enabled,
          send_at: v.daily?.send_at ? v.daily.send_at.format('HH:mm') : '08:00',
          weekday: 1,
        },
        weekly: {
          enabled: !!v.weekly?.enabled,
          send_at: v.weekly?.send_at ? v.weekly.send_at.format('HH:mm') : '08:00',
          weekday: v.weekly?.weekday || 1,
        },
      }),
    onSuccess: (d) => {
      message.success('已保存')
      fillForm(d)
      qc.invalidateQueries({ queryKey: ['settings-report-schedules'] })
    },
    onError: (e: any) => message.error(e?.response?.data?.error || '保存失败'),
  })

  // 预览：生成当前周期报告内容，确认后立即入队发送。
  const [preview, setPreview] = useState<{ kind: ReportKind; title: string; markdown: string } | null>(null)
  const [previewing, setPreviewing] = useState<ReportKind | null>(null)
  const doPreview = async (kind: ReportKind) => {
    setPreviewing(kind)
    try {
      const r = await settingsApi.previewReport(kind)
      setPreview({ kind, title: r.title, markdown: r.markdown })
    } catch (e: any) {
      message.error(e?.response?.data?.error || '生成预览失败')
    } finally {
      setPreviewing(null)
    }
  }
  const run = useMutation({
    mutationFn: (kind: ReportKind) => settingsApi.runReport(kind),
    onSuccess: () => {
      message.success('已入队，稍后将推送到所有启用的通知渠道（可在「任务」页查看执行状态）')
      setPreview(null)
      qc.invalidateQueries({ queryKey: ['jobs'] })
    },
    onError: (e: any) => message.error(e?.response?.data?.error || '入队失败'),
  })

  return (
    <Card loading={isLoading} style={{ maxWidth: 720 }}>
      <Typography.Paragraph type="secondary">
        到点自动生成团队总览与个人工作日报/周报并推送到「通知」页中<b>所有启用的渠道</b>：
        包含团队总览（活跃人数、项目数、功能数、总代码量、平均分与重点问题）及每人一份按项目分组的报告
        （完成的功能与实现内容、增删行数、四维质量评分与重点问题提醒）。
        日报默认每天 08:00 汇总前一天全天，周报默认每周一 08:00 汇总前 7 天；时间均为北京时间，周期内没有审查记录也会发送简报。默认关闭。
        已发送的报告可在 <Link to="/admin/reports">报告记录</Link> 回看。
      </Typography.Paragraph>
      <Form form={form} layout="vertical" onFinish={(v) => save.mutate(v)}>
        <Card
          size="small"
          title="日报"
          style={{ marginBottom: 16 }}
          extra={
            <Form.Item name={['daily', 'enabled']} valuePropName="checked" noStyle>
              <Switch checkedChildren="启用" unCheckedChildren="停用" />
            </Form.Item>
          }
        >
          <Form.Item label="每天推送时间" name={['daily', 'send_at']} rules={[{ required: true }]}>
            <TimePicker format="HH:mm" minuteStep={5} allowClear={false} showNow={false} style={{ width: 160 }} />
          </Form.Item>
          <Typography.Text type="secondary">每天定时发送团队总览与每人一份按项目分组的工作日报（功能、代码量、质量评分与重点问题）。</Typography.Text>
        </Card>
        <Card
          size="small"
          title="周报"
          style={{ marginBottom: 16 }}
          extra={
            <Form.Item name={['weekly', 'enabled']} valuePropName="checked" noStyle>
              <Switch checkedChildren="启用" unCheckedChildren="停用" />
            </Form.Item>
          }
        >
          <Space size="middle" wrap>
            <Form.Item label="每周" name={['weekly', 'weekday']} rules={[{ required: true }]} style={{ marginBottom: 0 }}>
              <Select options={WEEKDAY_OPTIONS} style={{ width: 110 }} />
            </Form.Item>
            <Form.Item label="推送时间" name={['weekly', 'send_at']} rules={[{ required: true }]} style={{ marginBottom: 0 }}>
              <TimePicker format="HH:mm" minuteStep={5} allowClear={false} showNow={false} style={{ width: 140 }} />
            </Form.Item>
          </Space>
          <Typography.Paragraph type="secondary" style={{ marginTop: 12, marginBottom: 0 }}>
            每周定时发送团队总览与每人一份按项目分组的工作周报（汇总前 7 天的功能、代码量、质量评分与重点问题）。
          </Typography.Paragraph>
        </Card>
        <Space>
          <Button type="primary" htmlType="submit" loading={save.isPending}>保存</Button>
          <Button loading={previewing === 'daily'} onClick={() => doPreview('daily')}>预览日报</Button>
          <Button loading={previewing === 'weekly'} onClick={() => doPreview('weekly')}>预览周报</Button>
        </Space>
      </Form>
      <Modal
        open={!!preview}
        title={preview?.title}
        width={680}
        onCancel={() => setPreview(null)}
        footer={[
          <Button key="close" onClick={() => setPreview(null)}>关闭</Button>,
          <Button
            key="send"
            type="primary"
            loading={run.isPending}
            onClick={() => preview && run.mutate(preview.kind)}
          >
            确认发送
          </Button>,
        ]}
      >
        <Typography.Paragraph type="secondary" style={{ marginBottom: 8 }}>
          报告以<b>人</b>为单位：以下为全员拼接预览，实际发送时<b>每位成员各收到一条只含本人工作的独立报告</b>（推送到所有启用渠道），「确认发送」立即执行。
        </Typography.Paragraph>
        <div
          style={{
            whiteSpace: 'pre-wrap',
            background: '#fafafa',
            border: '1px solid #f0f0f0',
            borderRadius: 8,
            padding: 12,
            maxHeight: 420,
            overflow: 'auto',
            fontSize: 13,
            lineHeight: 1.8,
          }}
        >
          {preview?.markdown}
        </div>
      </Modal>
    </Card>
  )
}

function DimensionsPane() {
  const qc = useQueryClient()
  const { message } = App.useApp()
  const [form] = Form.useForm<{ dimensions: DimensionSpec[] }>()
  const { data, isLoading } = useQuery({
    queryKey: ['settings-dimensions'],
    queryFn: settingsApi.getDimensions,
  })
  useEffect(() => {
    if (data) form.setFieldsValue({ dimensions: data })
  }, [data, form])

  const save = useMutation({
    mutationFn: (v: { dimensions: DimensionSpec[] }) => settingsApi.updateDimensions(v.dimensions),
    onSuccess: (data) => {
      message.success('已保存')
      form.setFieldsValue({ dimensions: data.dimensions })
      qc.invalidateQueries({ queryKey: ['settings-dimensions'] })
    },
    onError: (e: any) => message.error(e?.response?.data?.error || '保存失败'),
  })

  const newDim = (): DimensionSpec => ({
    key: '', label: '', description: '', weight: 1,
  })

  return (
    <Card
      loading={isLoading}
      title="打分维度"
      extra={
        <Button onClick={() => form.setFieldsValue({ dimensions: DEFAULT_DIMENSIONS })}>恢复默认</Button>
      }
    >
      <Typography.Paragraph type="secondary">
        定义全局打分维度：名称（展示用）、标识（小写字母/数字/下划线）、权重（保存时自动归一化为百分比），以及一段评分标准描述（喂给 AI）。
      </Typography.Paragraph>
      <Form form={form} layout="vertical" onFinish={(v) => save.mutate(v)}>
        <Form.List name="dimensions">
          {(fields, { add, remove }) => (
            <Space direction="vertical" style={{ width: '100%' }} size="middle">
              {fields.map(({ key, name }) => (
                <Card key={key} size="small" title={`维度 ${name + 1}`} extra={
                  <Popconfirm title="删除该维度？" onConfirm={() => remove(name)}>
                    <Button danger size="small">删除</Button>
                  </Popconfirm>
                }>
                  <Space style={{ width: '100%' }} size="middle" wrap>
                    <Form.Item
                      label="名称" name={[name, 'label']} rules={[{ required: true, message: '请填写名称' }]}
                    >
                      <Input placeholder="安全性" style={{ width: 180 }} />
                    </Form.Item>
                    <Form.Item
                      label="标识" name={[name, 'key']}
                      rules={[
                        { required: true, message: '请填写标识' },
                        { pattern: /^[a-z0-9_]+$/, message: '仅小写字母、数字、下划线' },
                      ]}
                    >
                      <Input placeholder="security" style={{ width: 180 }} />
                    </Form.Item>
                    <Form.Item label="权重" name={[name, 'weight']} rules={[{ required: true }]}>
                      <InputNumber min={0} step={0.1} style={{ width: 120 }} />
                    </Form.Item>
                  </Space>
                  <Form.Item label="评分标准描述" name={[name, 'description']}>
                    <Input.TextArea
                      rows={2}
                      placeholder="评估代码的安全风险：注入、鉴权、敏感信息泄露、依赖漏洞等。"
                    />
                  </Form.Item>
                </Card>
              ))}
              <Button onClick={() => add(newDim())}>+ 添加维度</Button>
            </Space>
          )}
        </Form.List>
        <Button type="primary" htmlType="submit" loading={save.isPending} style={{ marginTop: 16 }}>保存</Button>
      </Form>
    </Card>
  )
}

// 审查护栏默认值，与后端 domain.DefaultReview* 常量一致。
const DEFAULT_LIMITS: ReviewLimits = { window_days: 5, max_files: 40, timeout_sec: 600 }

function ReviewLimitsPane() {
  const qc = useQueryClient()
  const { message } = App.useApp()
  const [form] = Form.useForm<ReviewLimits>()
  const { data, isLoading } = useQuery({
    queryKey: ['settings-review-limits'],
    queryFn: settingsApi.getReviewLimits,
  })
  useEffect(() => {
    if (data) form.setFieldsValue(data)
  }, [data, form])

  const save = useMutation({
    mutationFn: settingsApi.updateReviewLimits,
    onSuccess: (d) => {
      message.success('已保存')
      form.setFieldsValue(d)
      qc.invalidateQueries({ queryKey: ['settings-review-limits'] })
    },
    onError: (e: any) => message.error(e?.response?.data?.error || '保存失败'),
  })

  return (
    <Card
      loading={isLoading}
      title="审查范围与时长"
      style={{ maxWidth: 720 }}
      extra={<Button onClick={() => form.setFieldsValue(DEFAULT_LIMITS)}>恢复默认</Button>}
    >
      <Typography.Paragraph type="secondary">
        控制单次审查的覆盖范围与最长耗时，避免一次提交跨度过大或文件过多导致审查过久。规则已写入 AI 审查技能：超过范围时 AI 只审最近改动的部分，并在报告中注明抽样。
      </Typography.Paragraph>
      <Form form={form} layout="vertical" onFinish={(v) => save.mutate(v)} initialValues={DEFAULT_LIMITS}>
        <Form.Item
          label="提交时间窗口（天）"
          name="window_days"
          tooltip="只审查距离最后一次提交（head）最近 N 天内的提交；触发方给的 base 跨越更久时会自动收窄。设为 0 使用默认值 5。"
          rules={[{ required: true }]}
        >
          <InputNumber min={0} max={365} precision={0} style={{ width: 200 }} addonAfter="天" />
        </Form.Item>
        <Form.Item
          label="最多审查文件数"
          name="max_files"
          tooltip="窗口内改动文件超过该数量时，只把「最近改动」的一批文件交给 AI 审查，其余在总数中统计但不要求逐一审。"
          rules={[{ required: true }]}
        >
          <InputNumber min={1} max={2000} precision={0} style={{ width: 200 }} addonAfter="个文件" />
        </Form.Item>
        <Form.Item
          label="墙钟超时（秒）"
          name="timeout_sec"
          tooltip="从 AI 开始审查到必须出报告的最长墙钟时间；到点强制收束，按已分析内容提交。最小 60 秒。"
          rules={[{ required: true }]}
        >
          <InputNumber min={60} max={3600} precision={0} style={{ width: 200 }} addonAfter="秒" />
        </Form.Item>
        <Typography.Text type="secondary" style={{ display: 'block', marginBottom: 16 }}>
          当前默认：最近 {DEFAULT_LIMITS.window_days} 天 / 最多 {DEFAULT_LIMITS.max_files} 个文件 / 约 {Math.round(DEFAULT_LIMITS.timeout_sec / 60)} 分钟超时。
        </Typography.Text>
        <Button type="primary" htmlType="submit" loading={save.isPending}>保存</Button>
      </Form>
    </Card>
  )
}

// DEFAULT_DIMENSIONS 与后端 domain.DefaultDimensions 保持一致的内置默认值。
const DEFAULT_DIMENSIONS: DimensionSpec[] = [
  { key: 'architecture', label: '架构', weight: 0.2, description: '代码结构、模块划分、耦合度、抽象与设计合理性。' },
  { key: 'quality', label: '质量', weight: 0.3, description: '代码正确性、可读性、命名、重复、测试覆盖与边界处理。' },
  { key: 'security', label: '安全', weight: 0.3, description: '注入、硬编码凭据、越权、敏感信息泄露、不安全依赖等安全风险。' },
  { key: 'maintainability', label: '可维护性', weight: 0.2, description: '可扩展性、复杂度、注释文档、未来修改成本与技术债。' },
]

function ServerPane() {
  const qc = useQueryClient()
  const { message } = App.useApp()
  const [form] = Form.useForm()
  const { data, isLoading } = useQuery({
    queryKey: ['settings-server'],
    queryFn: settingsApi.getServer,
  })
  useEffect(() => {
    if (data) form.setFieldsValue({ base_url: data.base_url })
  }, [data, form])
  const save = useMutation({
    mutationFn: settingsApi.updateServer,
    onSuccess: () => {
      message.success('已保存')
      qc.invalidateQueries({ queryKey: ['settings-server'] })
    },
  })
  return (
    <Card loading={isLoading} style={{ maxWidth: 640 }}>
      <Form form={form} layout="vertical" onFinish={(v) => save.mutate(v)}>
        <Form.Item label="对外基础地址" name="base_url" rules={[{ required: true }]} extra="通知卡片中的报告链接使用该地址，请填团队可访问的地址">
          <Input placeholder="https://review.example.com" />
        </Form.Item>
        <Button type="primary" htmlType="submit" loading={save.isPending}>保存</Button>
      </Form>
    </Card>
  )
}

function SecurityPane() {
  const { message } = App.useApp()
  const [form] = Form.useForm()
  const change = useMutation({
    mutationFn: settingsApi.changePassword,
    onSuccess: () => {
      message.success('密码已修改，请重新登录')
      setTimeout(() => {
        localStorage.removeItem('token')
        location.href = '/login'
      }, 1000)
    },
  })
  return (
    <Card style={{ maxWidth: 640 }}>
      <Form form={form} layout="vertical" onFinish={(v) => change.mutate(v)}>
        <Form.Item label="原密码" name="old_password" rules={[{ required: true }]}>
          <Input.Password />
        </Form.Item>
        <Form.Item label="新密码" name="new_password" rules={[{ required: true, min: 6 }]}>
          <Input.Password />
        </Form.Item>
        <Button type="primary" htmlType="submit" loading={change.isPending}>修改密码</Button>
      </Form>
    </Card>
  )
}
