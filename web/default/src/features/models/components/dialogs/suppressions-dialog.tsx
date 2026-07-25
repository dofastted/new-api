/*
Copyright (C) 2023-2026 QuantumNous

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
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Loader2, RotateCcw } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Dialog } from '@/components/dialog'
import { Button } from '@/components/ui/button'
import {
  Empty,
  EmptyDescription,
  EmptyHeader,
  EmptyTitle,
} from '@/components/ui/empty'

import {
  listCatalogSuppressions,
  restoreCatalogSuppression,
  type ModelRegistrySuppression,
} from '../../api'
import { modelsQueryKeys } from '../../lib'

type SuppressionsDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
}

export function SuppressionsDialog({
  open,
  onOpenChange,
}: SuppressionsDialogProps) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()

  const { data, isLoading, refetch, isFetching } = useQuery({
    queryKey: [...modelsQueryKeys.all, 'suppressions'] as const,
    queryFn: listCatalogSuppressions,
    enabled: open,
  })

  const items: ModelRegistrySuppression[] = data?.data ?? []

  const restoreMutation = useMutation({
    mutationFn: (canonicalModelId: string) =>
      restoreCatalogSuppression(canonicalModelId),
    onSuccess: async (res, canonicalModelId) => {
      if (!res.success) {
        toast.error(res.message || t('Restore failed'))
        return
      }
      toast.success(
        t('Restored draft for {{name}}', { name: canonicalModelId })
      )
      await Promise.all([
        refetch(),
        queryClient.invalidateQueries({ queryKey: modelsQueryKeys.all }),
      ])
    },
    onError: (err: Error) => {
      toast.error(err.message || t('Restore failed'))
    },
  })

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title={t('Suppressed Models')}
      description={t(
        'Official-discovered registry rows deleted by admins. Restore creates a fresh draft only; old metadata, status, ability, and routing are not restored.'
      )}
      contentClassName='flex max-h-[85vh] max-w-2xl flex-col gap-3 p-4'
      headerClassName='flex-shrink-0 text-start'
      contentHeight='min(74vh, 760px)'
    >
      {isLoading || isFetching ? (
        <div className='flex flex-1 items-center justify-center py-12'>
          <Loader2 className='h-6 w-6 animate-spin text-muted-foreground' />
        </div>
      ) : items.length === 0 ? (
        <Empty className='flex-1 border-0'>
          <EmptyHeader>
            <EmptyTitle>{t('No suppressions')}</EmptyTitle>
            <EmptyDescription>
              {t(
                'Deleted official registry models appear here and will not be recreated by catalog sync.'
              )}
            </EmptyDescription>
          </EmptyHeader>
        </Empty>
      ) : (
        <div className='flex-1 space-y-2 overflow-y-auto'>
          {items.map((item) => (
            <div
              key={item.id || item.canonical_model_id}
              className='flex items-start justify-between gap-3 rounded-md border px-3 py-2'
            >
              <div className='min-w-0 space-y-1'>
                <div className='flex items-center gap-2'>
                  <div className='truncate font-medium'>
                    {item.canonical_model_id}
                  </div>
                  <span className='shrink-0 rounded bg-muted px-1.5 py-0.5 text-[10px] uppercase tracking-wide text-muted-foreground'>
                    {!item.status || item.status === 'active'
                      ? t('Active')
                      : t('Restored')}
                  </span>
                </div>
                {item.model_name &&
                item.model_name !== item.canonical_model_id ? (
                  <div className='truncate text-xs text-muted-foreground'>
                    {t('Deleted as')}: {item.model_name}
                  </div>
                ) : null}
                <div className='text-xs text-muted-foreground'>
                  {item.actor || '—'}
                  {item.reason ? ` · ${item.reason}` : ''}
                  {item.source_snapshot_id
                    ? ` · ${item.source_snapshot_id}`
                    : ''}
                  {item.status &&
                  item.status !== 'active' &&
                  item.restored_by
                    ? ` · ${t('Restored by')} ${item.restored_by}`
                    : ''}
                </div>
              </div>
              {!item.status || item.status === 'active' ? (
                <Button
                  size='sm'
                  variant='outline'
                  disabled={restoreMutation.isPending}
                  onClick={() =>
                    restoreMutation.mutate(item.canonical_model_id)
                  }
                >
                  <RotateCcw className='h-3.5 w-3.5' />
                  {t('Restore draft')}
                </Button>
              ) : (
                <span className='shrink-0 text-xs text-muted-foreground'>
                  {t('History')}
                </span>
              )}
            </div>
          ))}
        </div>
      )}
    </Dialog>
  )
}
