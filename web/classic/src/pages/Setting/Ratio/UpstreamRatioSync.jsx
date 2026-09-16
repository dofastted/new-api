/*
Copyright (C) 2025 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/

import React, { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Banner,
  Button,
  Checkbox,
  Form,
  Input,
  Modal,
  Select,
  Space,
  Spin,
  Switch,
  Table,
  Tag,
  Typography,
} from '@douyinfe/semi-ui';
import { RefreshCw, Search } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import {
  selectFilter,
  showError,
  showInfo,
  showSuccess,
} from '../../../helpers';
import {
  CHANNEL_PRICING_IMPORT_OPTION,
  CHANNEL_PRICING_IMPORT_STORAGE_KEY,
} from '../../../constants/channel-pricing.constants';
import {
  applyChannelPricing,
  fetchChannelPricingStatus,
  fetchStoredChannels,
  previewChannelPricing,
  setChannelPricingImportEnabled,
} from './channelPricingImportApi';

const { Text, Title } = Typography;

const formatConfig = (config) =>
  config == null ? '' : JSON.stringify(config, null, 2);

const timestampMilliseconds = (value) => {
  if (typeof value === 'number') {
    return value < 1000000000000 ? value * 1000 : value;
  }
  return Date.parse(value);
};

const formatTimestamp = (value) => {
  if (!value) return '-';
  const milliseconds = timestampMilliseconds(value);
  return Number.isFinite(milliseconds)
    ? new Date(milliseconds).toLocaleString()
    : String(value);
};

const readStoredChannelId = () => {
  const value = Number(localStorage.getItem(CHANNEL_PRICING_IMPORT_STORAGE_KEY));
  return Number.isInteger(value) && value > 0 ? value : undefined;
};

const ConfigBlock = ({ label, config, emptyLabel }) => (
  <div className='min-w-[260px]'>
    <Text strong>{label}</Text>
    {config == null ? (
      <div className='mt-1'>
        <Text type='tertiary'>{emptyLabel}</Text>
      </div>
    ) : (
      <pre className='mt-1 max-h-[220px] overflow-auto rounded bg-semi-color-fill-0 p-3 text-xs'>
        {formatConfig(config)}
      </pre>
    )}
  </div>
);

export default function UpstreamRatioSync(props) {
  const { t } = useTranslation();
  const optionEnabled = props.options?.[CHANNEL_PRICING_IMPORT_OPTION] === true;
  const [enabled, setEnabled] = useState(optionEnabled);
  const [initialLoading, setInitialLoading] = useState(true);
  const [toggleLoading, setToggleLoading] = useState(false);
  const [previewLoading, setPreviewLoading] = useState(false);
  const [applyLoading, setApplyLoading] = useState(false);
  const [loadError, setLoadError] = useState('');
  const [channels, setChannels] = useState([]);
  const [selectedChannelId, setSelectedChannelId] = useState(
    readStoredChannelId,
  );
  const [candidate, setCandidate] = useState(null);
  const [selectedModels, setSelectedModels] = useState([]);
  const [confirmedConflicts, setConfirmedConflicts] = useState([]);
  const [applyResult, setApplyResult] = useState(null);
  const [searchKeyword, setSearchKeyword] = useState('');
  const [now, setNow] = useState(Date.now());

  const clearPreview = useCallback(() => {
    setCandidate(null);
    setSelectedModels([]);
    setConfirmedConflicts([]);
    setApplyResult(null);
    setSearchKeyword('');
  }, []);

  const loadPageData = useCallback(async () => {
    setInitialLoading(true);
    setLoadError('');
    try {
      const [status, storedChannels] = await Promise.all([
        fetchChannelPricingStatus(),
        fetchStoredChannels(),
      ]);
      setEnabled(Boolean(status?.enabled));
      setChannels(storedChannels);
      setSelectedChannelId((current) => {
        if (storedChannels.some((channel) => channel.id === current)) {
          return current;
        }
        localStorage.removeItem(CHANNEL_PRICING_IMPORT_STORAGE_KEY);
        return undefined;
      });
    } catch (error) {
      const message = error.message || t('加载渠道价格导入失败');
      setLoadError(message);
      showError(message);
    } finally {
      setInitialLoading(false);
    }
  }, [t]);

  useEffect(() => {
    loadPageData();
  }, [loadPageData]);

  useEffect(() => {
    if (!candidate) return undefined;
    setNow(Date.now());
    const timer = window.setInterval(() => setNow(Date.now()), 15000);
    return () => window.clearInterval(timer);
  }, [candidate]);

  const expiresAt = candidate
    ? timestampMilliseconds(candidate.expires_at)
    : NaN;
  const candidateExpired =
    Boolean(candidate) && Number.isFinite(expiresAt) && now >= expiresAt;

  const channelOptions = useMemo(
    () =>
      channels.map((channel) => ({
        value: channel.id,
        label: `#${channel.id} ${channel.name}`,
      })),
    [channels],
  );

  const filteredRows = useMemo(() => {
    const rows = candidate?.rows || [];
    const keyword = searchKeyword.trim().toLowerCase();
    if (!keyword) return rows;
    return rows.filter((row) =>
      [row.canonical_model_id, ...(row.aliases || [])].some((name) =>
        String(name).toLowerCase().includes(keyword),
      ),
    );
  }, [candidate, searchKeyword]);

  const handleEnabledChange = async (nextEnabled) => {
    setToggleLoading(true);
    try {
      await setChannelPricingImportEnabled(nextEnabled);
      const status = await fetchChannelPricingStatus();
      const confirmedEnabled = Boolean(status?.enabled);
      setEnabled(confirmedEnabled);
      if (!confirmedEnabled) clearPreview();
      if (props.refresh) await props.refresh();
      showSuccess(
        confirmedEnabled
          ? t('渠道价格导入已启用')
          : t('渠道价格导入已禁用'),
      );
    } catch (error) {
      showError(error.message || t('更新渠道价格导入设置失败'));
    } finally {
      setToggleLoading(false);
    }
  };

  const handleChannelChange = (value) => {
    const channelId = Number(value);
    setSelectedChannelId(channelId);
    localStorage.setItem(
      CHANNEL_PRICING_IMPORT_STORAGE_KEY,
      String(channelId),
    );
    clearPreview();
  };

  const handlePreview = async () => {
    if (!selectedChannelId) {
      showError(t('请选择一个已保存渠道'));
      return;
    }

    setPreviewLoading(true);
    try {
      const data = await previewChannelPricing(selectedChannelId);
      const rows = Array.isArray(data?.rows) ? data.rows : [];
      setCandidate({ ...data, rows });
      setSelectedModels(
        rows
          .filter(
            (row) =>
              row.selectable &&
              row.supported &&
              row.selected_by_default &&
              !row.conflict,
          )
          .map((row) => row.canonical_model_id),
      );
      setConfirmedConflicts([]);
      setApplyResult(null);
      setSearchKeyword('');
      setNow(Date.now());
    } catch (error) {
      showError(error.message || t('预览渠道价格失败'));
    } finally {
      setPreviewLoading(false);
    }
  };

  const addSelectedModel = (modelId) => {
    setSelectedModels((current) =>
      current.includes(modelId) ? current : [...current, modelId],
    );
  };

  const removeSelectedModel = (modelId) => {
    setSelectedModels((current) => current.filter((id) => id !== modelId));
    setConfirmedConflicts((current) =>
      current.filter((id) => id !== modelId),
    );
  };

  const handleRowSelection = (row, checked) => {
    const modelId = row.canonical_model_id;
    if (!checked) {
      removeSelectedModel(modelId);
      return;
    }

    if (!row.conflict) {
      addSelectedModel(modelId);
      return;
    }

    Modal.confirm({
      title: t('确认替换本地价格'),
      content: (
        <Space vertical align='start'>
          <Text>
            {t('模型 {{model}} 已有本地价格，必须单独确认后才能替换。', {
              model: modelId,
            })}
          </Text>
          <Text>{t('并发校验使用当前本地配置哈希：')}</Text>
          <Text code>{row.old_local_hash}</Text>
        </Space>
      ),
      okText: t('确认替换'),
      cancelText: t('取消'),
      onOk: () => {
        addSelectedModel(modelId);
        setConfirmedConflicts((current) =>
          current.includes(modelId) ? current : [...current, modelId],
        );
      },
    });
  };

  const performApply = async () => {
    if (!candidate || candidateExpired) {
      showError(t('预览候选已过期，请重新预览'));
      return;
    }

    const selectedRows = candidate.rows.filter((row) =>
      selectedModels.includes(row.canonical_model_id),
    );
    if (selectedRows.length === 0) {
      showError(t('请选择至少一个可导入模型'));
      return;
    }

    const unconfirmedConflict = selectedRows.find(
      (row) =>
        row.conflict &&
        !confirmedConflicts.includes(row.canonical_model_id),
    );
    if (unconfirmedConflict) {
      showError(t('每个价格冲突都必须单独确认替换'));
      return;
    }

    setApplyLoading(true);
    try {
      const result = await applyChannelPricing({
        candidate_id: candidate.candidate_id,
        candidate_hash: candidate.candidate_hash,
        rows: selectedRows.map((row) => ({
          canonical_model_id: row.canonical_model_id,
          replace_existing: Boolean(row.conflict),
          expected_old_hash: row.conflict ? row.old_local_hash : '',
        })),
      });
      setApplyResult(result);
      if (result?.already_applied) {
        showInfo(t('该候选和所选模型已应用'));
      } else {
        showSuccess(
          t('已导入 {{count}} 个模型，定价版本为 {{revision}}', {
            count: result?.updated || 0,
            revision: result?.revision,
          }),
        );
      }
      if (props.refresh) await props.refresh();
    } catch (error) {
      showError(error.message || t('导入渠道价格失败'));
    } finally {
      setApplyLoading(false);
    }
  };

  const handleApply = () => {
    const selectedCount = selectedModels.length;
    if (selectedCount === 0) {
      showError(t('请选择至少一个可导入模型'));
      return;
    }
    Modal.confirm({
      title: t('确认导入价格'),
      content: t(
        '将导入明确勾选的 {{count}} 个模型，未勾选的模型不会更改。',
        { count: selectedCount },
      ),
      okText: t('导入选中项'),
      cancelText: t('取消'),
      onOk: performApply,
    });
  };

  const renderCurrentConfig = (row) => (
    <Space vertical align='start' spacing='tight'>
      <Text>
        {t('权威来源')}: {row.old_effective_authority || '-'}
      </Text>
      <ConfigBlock
        label={t('当前有效配置')}
        config={row.old_effective_config}
        emptyLabel={t('无值')}
      />
      <Text>
        {t('本地配置哈希')}: {row.old_local_hash || '-'}
      </Text>
      <ConfigBlock
        label={t('当前本地配置')}
        config={row.old_local_config}
        emptyLabel={t('无值')}
      />
    </Space>
  );

  const renderProposedConfig = (row) => (
    <Space vertical align='start' spacing='tight'>
      <Text>
        {t('来源')}: {row.origin}
      </Text>
      <Text>
        {t('建议配置哈希')}: {row.proposed_hash || '-'}
      </Text>
      <ConfigBlock
        label={t('建议配置')}
        config={row.proposed_config}
        emptyLabel={t('无值')}
      />
    </Space>
  );

  const columns = [
    {
      title: t('选择'),
      width: 120,
      fixed: 'left',
      render: (_, row) => {
        const conflictWithoutHash = row.conflict && !row.old_local_hash;
        const disabled =
          !enabled ||
          candidateExpired ||
          applyLoading ||
          !row.supported ||
          !row.selectable ||
          conflictWithoutHash;
        return (
          <Space vertical align='start' spacing='tight'>
            <Checkbox
              checked={selectedModels.includes(row.canonical_model_id)}
              disabled={disabled}
              onChange={(event) =>
                handleRowSelection(row, event.target.checked)
              }
            >
              {row.conflict &&
              confirmedConflicts.includes(row.canonical_model_id)
                ? t('已确认替换')
                : t('选择')}
            </Checkbox>
            {conflictWithoutHash && (
              <Text type='danger' size='small'>
                {t('缺少本地配置哈希')}
              </Text>
            )}
          </Space>
        );
      },
    },
    {
      title: t('模型'),
      dataIndex: 'canonical_model_id',
      width: 240,
      fixed: 'left',
      render: (modelId, row) => (
        <Space vertical align='start' spacing='tight'>
          <Text strong code>
            {modelId}
          </Text>
          {(row.aliases || []).length > 0 && (
            <div className='flex max-w-[300px] flex-wrap gap-1'>
              <Text type='tertiary'>{t('别名')}:</Text>
              {row.aliases.map((alias) => (
                <Tag key={alias} color='blue' type='light'>
                  {alias}
                </Tag>
              ))}
            </div>
          )}
        </Space>
      ),
    },
    {
      title: t('状态'),
      width: 170,
      render: (_, row) => (
        <div className='flex flex-wrap gap-1'>
          <Tag color={row.supported ? 'green' : 'red'}>
            {row.supported ? t('支持') : t('不支持')}
          </Tag>
          {row.conflict && <Tag color='orange'>{t('冲突')}</Tag>}
          {row.orphan && <Tag color='grey'>{t('孤立模型')}</Tag>}
          {!row.selectable && <Tag color='red'>{t('不可导入')}</Tag>}
        </div>
      ),
    },
    {
      title: t('当前价格'),
      width: 360,
      render: (_, row) => renderCurrentConfig(row),
    },
    {
      title: t('建议配置'),
      width: 360,
      render: (_, row) => renderProposedConfig(row),
    },
  ];

  const renderHeader = () => (
    <div className='flex w-full flex-col gap-3 md:flex-row md:items-center md:justify-between'>
      <div>
        <Title heading={5}>{t('渠道价格导入')}</Title>
        <Text type='tertiary'>
          {t('仅从已保存渠道预览价格，并逐项确认后导入。')}
        </Text>
      </div>
      <Space>
        <Switch
          checked={enabled}
          loading={toggleLoading}
          disabled={initialLoading || toggleLoading}
          onChange={handleEnabledChange}
        />
        <Text>{t('启用渠道价格导入')}</Text>
      </Space>
    </div>
  );

  return (
    <Form.Section text={renderHeader()}>
      <Spin spinning={initialLoading} size='large'>
        <Space vertical align='start' style={{ width: '100%' }} spacing='medium'>
          {loadError && (
            <Banner
              type='danger'
              description={loadError}
              action={
                <Button size='small' onClick={loadPageData}>
                  {t('重试')}
                </Button>
              }
            />
          )}

          {!enabled && !loadError && (
            <Banner
              type='warning'
              description={t(
                '渠道价格导入当前已关闭。启用后仍需手动预览、勾选并确认导入。',
              )}
            />
          )}

          <div className='flex w-full flex-col gap-2 md:flex-row'>
            <Select
              value={selectedChannelId}
              optionList={channelOptions}
              onChange={handleChannelChange}
              placeholder={t('选择已保存渠道')}
              filter={selectFilter}
              searchable
              disabled={!enabled || initialLoading || previewLoading}
              style={{ minWidth: 300 }}
              emptyContent={t('未找到可用渠道')}
            />
            <Button
              type='primary'
              icon={<RefreshCw size={14} />}
              loading={previewLoading}
              disabled={!enabled || !selectedChannelId || initialLoading}
              onClick={handlePreview}
            >
              {t('预览价格')}
            </Button>
          </div>

          {candidate && (
            <>
              <Banner
                type={candidateExpired ? 'danger' : 'info'}
                description={
                  <Space wrap>
                    <Text>
                      {t('渠道')}: #{candidate.channel?.id}{' '}
                      {candidate.channel?.name}
                    </Text>
                    <Text>
                      {t('获取时间')}: {formatTimestamp(candidate.fetched_at)}
                    </Text>
                    <Text>
                      {t('过期时间')}: {formatTimestamp(candidate.expires_at)}
                    </Text>
                    <Text>
                      {t('定价版本')}: {candidate.pricing_revision}
                    </Text>
                    {candidateExpired && (
                      <Text type='danger'>
                        {t('预览候选已过期，请重新预览')}
                      </Text>
                    )}
                  </Space>
                }
              />

              {applyResult && (
                <Banner
                  type='success'
                  description={
                    applyResult.already_applied
                      ? t('该候选和所选模型已应用')
                      : t(
                          '已导入 {{count}} 个模型，定价版本为 {{revision}}',
                          {
                            count: applyResult.updated,
                            revision: applyResult.revision,
                          },
                        )
                  }
                />
              )}

              <div className='flex w-full flex-col gap-2 md:flex-row md:items-center md:justify-between'>
                <Input
                  prefix={<Search size={14} />}
                  value={searchKeyword}
                  onChange={setSearchKeyword}
                  placeholder={t('搜索模型')}
                  showClear
                  style={{ maxWidth: 360 }}
                />
                <Button
                  type='primary'
                  loading={applyLoading}
                  disabled={
                    candidateExpired ||
                    selectedModels.length === 0 ||
                    previewLoading
                  }
                  onClick={handleApply}
                >
                  {t('导入选中项')} ({selectedModels.length})
                </Button>
              </div>

              <Table
                columns={columns}
                dataSource={filteredRows}
                rowKey='canonical_model_id'
                pagination={{
                  pageSize: 10,
                  showSizeChanger: true,
                  pageSizeOptions: ['10', '20', '50'],
                }}
                scroll={{ x: 1250 }}
                size='small'
              />
            </>
          )}
        </Space>
      </Spin>
    </Form.Section>
  );
}
