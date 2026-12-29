import { Card, Result, Space, Spin, Tag, Typography } from 'antd'
import { useParams } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import dayjs from 'dayjs'
import { reportsApi, type Report } from '../../api/reports'
import MarkdownView from '../../components/MarkdownView'

function periodText(r: Report): string {
  const start = dayjs(r.period_start)
  if (r.kind === 'weekly') {
    const end = dayjs(r.period_end).subtract(1, 'day')
    return `${start.format('YYYY-MM-DD')} ～ ${end.format('YYYY-MM-DD')}`
  }
  return start.format('YYYY-MM-DD')
}

export default function PublicWorkReportPage() {
  const { token = '' } = useParams()
  const { data: report, isLoading, isError } = useQuery({
    queryKey: ['public-work-report', token],
    queryFn: () => reportsApi.getPublic(token),
    enabled: !!token,
    retry: false,
  })

  if (isLoading) {
    return (
      <div style={{ display: 'flex', justifyContent: 'center', padding: 80 }}>
        <Spin size="large" />
      </div>
    )
  }

  if (isError || !report) {
    return <Result status="404" title="报告不存在" subTitle="该链接无效或报告已被删除" />
  }

  return (
    <div style={{ maxWidth: 960, margin: '24px auto', padding: '0 16px' }}>
      <Card>
        <div style={{ marginBottom: 16 }}>
          <Typography.Title level={3} style={{ marginTop: 0, marginBottom: 8 }}>
            {report.title}
          </Typography.Title>
          <Space wrap size={8}>
            <Tag color={report.kind === 'weekly' ? 'purple' : 'geekblue'}>
              {report.kind === 'weekly' ? '周报' : '日报'}
            </Tag>
            {report.author ? <Tag color="blue">{report.author}</Tag> : <Tag>团队总览</Tag>}
            <Typography.Text type="secondary">统计周期：{periodText(report)}</Typography.Text>
            <Typography.Text type="secondary">
              生成时间：{dayjs(report.created_at).format('YYYY-MM-DD HH:mm')}
            </Typography.Text>
          </Space>
        </div>
        <MarkdownView content={report.content || ''} />
      </Card>
    </div>
  )
}
