/*
Copyright (C) 2023-2026 QuantumNous
*/
import React, { useCallback, useEffect, useState } from 'react';
import { Button, Empty, Modal, Spin, Table, Typography } from '@douyinfe/semi-ui';
import { API, showError, showSuccess } from '../../../../helpers';

const SuppressionsModal = ({ visible, onClose, onRestored, t }) => {
  const [loading, setLoading] = useState(false);
  const [restoring, setRestoring] = useState('');
  const [items, setItems] = useState([]);

  const fetchItems = useCallback(async () => {
    setLoading(true);
    try {
      const res = await API.get('/api/catalog/suppressions');
      if (res?.data?.success) {
        setItems(res.data.data || []);
      } else {
        showError(res?.data?.message || t('加载失败'));
      }
    } catch (e) {
      showError(e.message || t('加载失败'));
    } finally {
      setLoading(false);
    }
  }, [t]);

  useEffect(() => {
    if (visible) {
      fetchItems();
    } else {
      setItems([]);
    }
  }, [visible, fetchItems]);

  const handleRestore = async (canonical) => {
    setRestoring(canonical);
    try {
      const res = await API.post('/api/catalog/suppressions/restore', {
        canonical_model_id: canonical,
      });
      if (res?.data?.success) {
        showSuccess(t('已恢复为草稿'));
        await fetchItems();
        onRestored?.(canonical);
      } else {
        showError(res?.data?.message || t('恢复失败'));
      }
    } catch (e) {
      showError(e.message || t('恢复失败'));
    } finally {
      setRestoring('');
    }
  };

  const columns = [
    {
      title: t('Canonical'),
      dataIndex: 'canonical_model_id',
      render: (text) => <Typography.Text strong>{text}</Typography.Text>,
    },
    {
      title: t('状态'),
      dataIndex: 'status',
      width: 100,
      render: (status) =>
        !status || status === 'active' ? t('抑制中') : t('已恢复'),
    },
    {
      title: t('Actor'),
      dataIndex: 'actor',
      width: 120,
    },
    {
      title: t('Reason'),
      dataIndex: 'reason',
      width: 140,
    },
    {
      title: t('操作'),
      width: 120,
      render: (_, row) =>
        !row.status || row.status === 'active' ? (
          <Button
            size='small'
            loading={restoring === row.canonical_model_id}
            onClick={() => handleRestore(row.canonical_model_id)}
          >
            {t('恢复草稿')}
          </Button>
        ) : (
          <Typography.Text type='tertiary'>
            {row.restored_by || t('历史')}
          </Typography.Text>
        ),
    },
  ];

  return (
    <Modal
      title={t('已抑制模型')}
      visible={visible}
      onCancel={onClose}
      footer={null}
      width={760}
    >
      <div className='mb-2 text-[var(--semi-color-text-2)] text-sm'>
        {t(
          '删除官方发现的本地 registry 后写入 suppression，catalog sync 不会重建。恢复仅创建 status=0 草稿，不恢复旧元数据/ability/routing。',
        )}
      </div>
      {loading ? (
        <div className='flex justify-center py-10'>
          <Spin />
        </div>
      ) : items.length === 0 ? (
        <Empty description={t('暂无 suppression')} />
      ) : (
        <Table
          size='small'
          rowKey={(r) => r.id || r.canonical_model_id}
          columns={columns}
          dataSource={items}
          pagination={false}
        />
      )}
    </Modal>
  );
};

export default SuppressionsModal;
