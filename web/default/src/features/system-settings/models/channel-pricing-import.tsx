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
import { RefreshCcw } from 'lucide-react'
import { useEffect, useId, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import {
  Field,
  FieldContent,
  FieldDescription,
  FieldGroup,
  FieldLabel,
} from '@/components/ui/field'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { searchChannels } from '@/features/channels/api'
import type { Channel } from '@/features/channels/types'

import {
  applyChannelPricing,
  getChannelPricingStatus,
  previewChannelPricing,
} from '../api'
import { useUpdateOption } from '../hooks/use-update-option'
import type {
  ChannelPricingApplyResponse,
  ChannelPricingConfig,
  ChannelPricingPreview,
  ChannelPricingPreviewRow,
} from '../types'

const channelPricingQueryKeys = {
  status: ['channel-pricing', 'status'] as const,
  channels: ['channel-pricing', 'stored-channels'] as const,
}

const authorityLabels: Record<
  ChannelPricingPreviewRow['old_effective_authority'],
  string
> = {
  local: 'Local',
  official: 'Official',
  unpriced: 'Unpriced',
}

function formatCandidateTime(timestamp: number): string {
  if (!Number.isFinite(timestamp) || timestamp <= 0) return '-'
  return new Date(timestamp * 1000).toLocaleString()
}

function candidateTimeIso(timestamp: number): string | undefined {
  if (!Number.isFinite(timestamp) || timestamp <= 0) return undefined
  return new Date(timestamp * 1000).toISOString()
}

function PricingConfigPanel({
  title,
  config,
}: {
  title: string
  config?: ChannelPricingConfig
}) {
  const { t } = useTranslation()

  return (
    <div className='min-w-0'>
      <div className='mb-1 text-sm font-medium'>{title}</div>
      <pre className='bg-muted/50 text-foreground max-h-56 min-h-20 overflow-auto rounded-lg border p-3 font-mono text-xs break-words whitespace-pre-wrap'>
        {config ? JSON.stringify(config, null, 2) : t('No configuration')}
      </pre>
    </div>
  )
}

function ChannelPricingRowCard({
  row,
  selected,
  replacementConfirmed,
  onSelectedChange,
  onReplacementConfirmedChange,
}: {
  row: ChannelPricingPreviewRow
  selected: boolean
  replacementConfirmed: boolean
  onSelectedChange: (selected: boolean) => void
  onReplacementConfirmedChange: (confirmed: boolean) => void
}) {
  const { t } = useTranslation()
  const checkboxId = useId()
  const replacementCheckboxId = useId()
  const canSelect =
    row.selectable &&
    row.supported &&
    (!row.conflict || row.old_local_hash.length > 0)

  return (
    <article
      className='bg-card rounded-xl border p-3 sm:p-4'
      aria-labelledby={`${checkboxId}-model`}
    >
      <div className='flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between'>
        <div className='min-w-0 space-y-2'>
          <div className='flex flex-wrap items-center gap-2'>
            <h4
              id={`${checkboxId}-model`}
              className='min-w-0 font-mono text-sm font-semibold break-all'
            >
              {row.canonical_model_id}
            </h4>
            <Badge variant='outline'>
              {t(authorityLabels[row.old_effective_authority])}
            </Badge>
            {row.conflict ? (
              <Badge variant='destructive'>{t('Conflict')}</Badge>
            ) : null}
            {row.orphan ? <Badge variant='outline'>{t('Orphan')}</Badge> : null}
            {!row.supported ? (
              <Badge variant='destructive'>{t('Unsupported')}</Badge>
            ) : null}
            {!row.selectable ? (
              <Badge variant='secondary'>{t('Not selectable')}</Badge>
            ) : null}
          </div>

          <div className='flex flex-wrap items-center gap-1.5 text-xs'>
            <span className='text-muted-foreground'>{t('Aliases')}:</span>
            {row.aliases.length > 0 ? (
              row.aliases.map((alias) => (
                <Badge key={alias} variant='secondary' className='font-mono'>
                  {alias}
                </Badge>
              ))
            ) : (
              <span className='text-muted-foreground'>{t('None')}</span>
            )}
          </div>
        </div>

        <div className='grid shrink-0 gap-3 rounded-lg border px-3 py-2'>
          <div className='flex items-start gap-2'>
            <Checkbox
              id={checkboxId}
              checked={selected}
              disabled={!canSelect}
              onCheckedChange={(checked) => onSelectedChange(checked === true)}
            />
            <label
              htmlFor={checkboxId}
              className='cursor-pointer text-sm leading-none font-medium'
            >
              {t('Import this price')}
            </label>
          </div>
          {row.conflict ? (
            <div className='flex items-start gap-2 border-t pt-3'>
              <Checkbox
                id={replacementCheckboxId}
                checked={replacementConfirmed}
                disabled={!selected}
                onCheckedChange={(checked) =>
                  onReplacementConfirmedChange(checked === true)
                }
                aria-describedby={`${replacementCheckboxId}-description`}
              />
              <div className='grid gap-0.5'>
                <label
                  htmlFor={replacementCheckboxId}
                  className='cursor-pointer text-sm leading-none font-medium'
                >
                  {t('Replace existing local price')}
                </label>
                <p
                  id={`${replacementCheckboxId}-description`}
                  className='text-muted-foreground max-w-sm text-xs'
                >
                  {t(
                    'Existing local prices are unselected by default and require confirmation for each model.'
                  )}
                </p>
              </div>
            </div>
          ) : null}
        </div>
      </div>

      <div className='mt-4 grid gap-3 lg:grid-cols-3'>
        <PricingConfigPanel
          title={t('Complete current configuration')}
          config={row.old_effective_config}
        />
        <PricingConfigPanel
          title={t('Complete existing local configuration')}
          config={row.old_local_config}
        />
        <PricingConfigPanel
          title={t('Complete proposed configuration')}
          config={row.proposed_config}
        />
      </div>
    </article>
  )
}

export function ChannelPricingImport({
  optionEnabled,
}: {
  optionEnabled: boolean
}) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const updateOption = useUpdateOption()
  const [selectedChannelId, setSelectedChannelId] = useState<number | null>(
    null
  )
  const [candidate, setCandidate] = useState<ChannelPricingPreview | null>(null)
  const [selectedCanonicalIds, setSelectedCanonicalIds] = useState<Set<string>>(
    new Set()
  )
  const [confirmedConflictIds, setConfirmedConflictIds] = useState<Set<string>>(
    new Set()
  )
  const [candidateExpired, setCandidateExpired] = useState(false)
  const [applyResult, setApplyResult] = useState<
    NonNullable<ChannelPricingApplyResponse['data']> | undefined
  >()

  const statusQuery = useQuery({
    queryKey: channelPricingQueryKeys.status,
    queryFn: getChannelPricingStatus,
  })
  const serverEnabled =
    statusQuery.data?.success === true &&
    statusQuery.data.data?.enabled === true
  const switchChecked = statusQuery.data?.success
    ? statusQuery.data.data?.enabled === true
    : optionEnabled

  const channelsQuery = useQuery({
    queryKey: channelPricingQueryKeys.channels,
    enabled: serverEnabled,
    queryFn: async (): Promise<Channel[]> => {
      const first = await searchChannels({
        keyword: '',
        p: 1,
        page_size: 100,
        sort_by: 'id',
        sort_order: 'asc',
        status: 'enabled',
      })
      if (!first.success || !first.data) {
        throw new Error(first.message || t('Failed to load'))
      }
      const pageSize = 100
      const pageCount = Math.ceil(first.data.total / pageSize)
      if (pageCount <= 1) return first.data.items

      const remainingPages = await Promise.all(
        Array.from({ length: pageCount - 1 }, (_, index) =>
          searchChannels({
            keyword: '',
            p: index + 2,
            page_size: pageSize,
            sort_by: 'id',
            sort_order: 'asc',
            status: 'enabled',
          })
        )
      )
      const items = [...first.data.items]
      for (const page of remainingPages) {
        if (!page.success || !page.data) {
          throw new Error(page.message || t('Failed to load'))
        }
        items.push(...page.data.items)
      }
      return items
    },
  })

  const previewMutation = useMutation({ mutationFn: previewChannelPricing })
  const applyMutation = useMutation({ mutationFn: applyChannelPricing })

  useEffect(() => {
    if (!candidate) {
      setCandidateExpired(false)
      return
    }

    const expiresIn = candidate.expires_at * 1000 - Date.now()
    if (expiresIn <= 0) {
      setCandidateExpired(true)
      return
    }

    setCandidateExpired(false)
    const timeoutId = window.setTimeout(
      () => setCandidateExpired(true),
      expiresIn
    )
    return () => window.clearTimeout(timeoutId)
  }, [candidate])

  const selectedRows = useMemo(
    () =>
      candidate?.rows.filter((row) =>
        selectedCanonicalIds.has(row.canonical_model_id)
      ) ?? [],
    [candidate, selectedCanonicalIds]
  )
  const hasUnconfirmedConflict = selectedRows.some(
    (row) => row.conflict && !confirmedConflictIds.has(row.canonical_model_id)
  )

  const handleToggle = async (checked: boolean) => {
    try {
      const response = await updateOption.mutateAsync({
        key: 'ChannelPricingImportEnabled',
        value: checked,
      })
      if (response.success) {
        await queryClient.invalidateQueries({
          queryKey: channelPricingQueryKeys.status,
        })
      }
    } catch {
      // The shared option mutation reports the error.
    }
  }

  const handlePreview = async () => {
    if (selectedChannelId === null) return

    setApplyResult(undefined)
    try {
      const response = await previewMutation.mutateAsync({
        channel_id: selectedChannelId,
      })
      if (!response.success || !response.data) {
        toast.error(response.message || t('Operation failed'))
        return
      }

      setCandidate(response.data)
      setConfirmedConflictIds(new Set())
      setSelectedCanonicalIds(
        new Set(
          response.data.rows
            .filter(
              (row) =>
                row.selectable &&
                row.supported &&
                !row.conflict &&
                row.selected_by_default
            )
            .map((row) => row.canonical_model_id)
        )
      )
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : t('Operation failed')
      )
    }
  }

  const handleApply = async () => {
    if (
      !candidate ||
      selectedRows.length === 0 ||
      candidateExpired ||
      hasUnconfirmedConflict
    )
      return

    try {
      const response = await applyMutation.mutateAsync({
        candidate_id: candidate.candidate_id,
        candidate_hash: candidate.candidate_hash,
        rows: selectedRows.map((row) => ({
          canonical_model_id: row.canonical_model_id,
          replace_existing: row.conflict,
          expected_old_hash: row.conflict ? row.old_local_hash : '',
        })),
      })
      if (!response.success || !response.data) {
        toast.error(response.message || t('Operation failed'))
        return
      }

      setApplyResult(response.data)
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: ['model-pricing'],
          refetchType: 'active',
        }),
        queryClient.invalidateQueries({
          queryKey: ['pricing'],
          refetchType: 'active',
        }),
      ])
      toast.success(t('Operation successful'))
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : t('Operation failed')
      )
    }
  }

  const channels = channelsQuery.data ?? []
  const channelItems = channels.map((channel) => ({
    value: String(channel.id),
    label: `${channel.name} (#${channel.id})`,
  }))

  return (
    <div className='space-y-5'>
      <FieldGroup className='gap-4'>
        <Field
          orientation='horizontal'
          data-disabled={updateOption.isPending || undefined}
          className='bg-muted/20 rounded-xl border p-3'
        >
          <FieldContent>
            <FieldLabel htmlFor='channel-pricing-import-enabled'>
              {t('Enable channel pricing import')}
            </FieldLabel>
            <FieldDescription>
              {t(
                'Preview prices from one stored channel and explicitly choose each local price to import.'
              )}
            </FieldDescription>
          </FieldContent>
          <Switch
            id='channel-pricing-import-enabled'
            checked={switchChecked}
            disabled={updateOption.isPending}
            onCheckedChange={handleToggle}
            aria-label={t('Enable channel pricing import')}
          />
        </Field>

        <Field data-disabled={!serverEnabled || undefined}>
          <FieldLabel htmlFor='channel-pricing-import-channel'>
            {t('Select a stored channel')}
          </FieldLabel>
          <div className='flex flex-col gap-2 sm:flex-row sm:items-center'>
            <Select
              items={channelItems}
              value={
                selectedChannelId === null ? null : String(selectedChannelId)
              }
              disabled={!serverEnabled || channelsQuery.isLoading}
              onValueChange={(value) => {
                setSelectedChannelId(value === null ? null : Number(value))
                setCandidate(null)
                setSelectedCanonicalIds(new Set())
                setApplyResult(undefined)
                setConfirmedConflictIds(new Set())
              }}
            >
              <SelectTrigger
                id='channel-pricing-import-channel'
                className='w-full sm:max-w-md'
                aria-label={t('Select a stored channel')}
              >
                <SelectValue placeholder={t('Select a stored channel')} />
              </SelectTrigger>
              <SelectContent alignItemWithTrigger={false}>
                <SelectGroup>
                  {channels.map((channel) => (
                    <SelectItem key={channel.id} value={String(channel.id)}>
                      <span className='min-w-0 truncate'>{channel.name}</span>
                      <span className='text-muted-foreground'>
                        #{channel.id}
                      </span>
                    </SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
            <Button
              type='button'
              onClick={handlePreview}
              disabled={
                !serverEnabled ||
                selectedChannelId === null ||
                previewMutation.isPending
              }
            >
              <RefreshCcw
                aria-hidden='true'
                className={
                  previewMutation.isPending
                    ? 'mr-2 size-4 animate-spin'
                    : 'mr-2 size-4'
                }
              />
              {previewMutation.isPending ? t('Previewing...') : t('Preview')}
            </Button>
          </div>
        </Field>
      </FieldGroup>

      {!serverEnabled && !statusQuery.isLoading ? (
        <Alert>
          <AlertTitle>{t('Channel pricing import is disabled')}</AlertTitle>
          <AlertDescription>
            {t('Enable it above before fetching a channel pricing preview.')}
          </AlertDescription>
        </Alert>
      ) : null}

      {channelsQuery.isError ? (
        <Alert variant='destructive'>
          <AlertTitle>{t('Failed to load')}</AlertTitle>
          <AlertDescription className='flex flex-wrap items-center justify-between gap-2'>
            <span>
              {channelsQuery.error instanceof Error
                ? channelsQuery.error.message
                : t('Operation failed')}
            </span>
            <Button
              type='button'
              variant='outline'
              size='sm'
              onClick={() => channelsQuery.refetch()}
            >
              {t('Retry')}
            </Button>
          </AlertDescription>
        </Alert>
      ) : null}

      {serverEnabled && !channelsQuery.isLoading && channels.length === 0 ? (
        <Alert>
          <AlertTitle>{t('No channels found')}</AlertTitle>
        </Alert>
      ) : null}

      {candidate ? (
        <section
          className='space-y-4'
          aria-labelledby='channel-pricing-preview-title'
        >
          <div className='flex flex-col gap-3 rounded-xl border p-3 sm:flex-row sm:items-start sm:justify-between sm:p-4'>
            <div className='space-y-1'>
              <h3 id='channel-pricing-preview-title' className='font-semibold'>
                {t('Channel pricing preview')}
              </h3>
              <div className='text-muted-foreground flex flex-wrap gap-x-4 gap-y-1 text-sm'>
                <span>
                  {t('Channel')}: {candidate.channel.name} (#
                  {candidate.channel.id})
                </span>
                <span>
                  {t('Fetched at')}:{' '}
                  <time dateTime={candidateTimeIso(candidate.fetched_at)}>
                    {formatCandidateTime(candidate.fetched_at)}
                  </time>
                </span>
                <span>
                  {t('Expires at')}:{' '}
                  <time dateTime={candidateTimeIso(candidate.expires_at)}>
                    {formatCandidateTime(candidate.expires_at)}
                  </time>
                </span>
                <span>
                  {t('Pricing revision')}: {candidate.pricing_revision}
                </span>
              </div>
            </div>
            <Badge variant='outline'>
              {t('Resulting authority')}: {t('Local')}
            </Badge>
          </div>

          {candidateExpired ? (
            <Alert variant='destructive'>
              <AlertTitle>{t('Preview expired')}</AlertTitle>
              <AlertDescription>
                {t('Fetch a new preview before applying channel prices.')}
              </AlertDescription>
            </Alert>
          ) : null}

          {applyResult ? (
            <Alert>
              <AlertTitle>
                {applyResult.already_applied
                  ? t('No changes')
                  : t('Operation successful')}
              </AlertTitle>
              <AlertDescription>
                {t('Pricing revision')}: {applyResult.revision}
              </AlertDescription>
            </Alert>
          ) : null}

          {candidate.rows.length === 0 ? (
            <Alert>
              <AlertTitle>{t('No data')}</AlertTitle>
            </Alert>
          ) : (
            <div className='space-y-3'>
              {candidate.rows.map((row) => (
                <ChannelPricingRowCard
                  key={row.canonical_model_id}
                  row={row}
                  selected={selectedCanonicalIds.has(row.canonical_model_id)}
                  replacementConfirmed={confirmedConflictIds.has(
                    row.canonical_model_id
                  )}
                  onSelectedChange={(selected) => {
                    setApplyResult(undefined)
                    if (!selected) {
                      setConfirmedConflictIds((current) => {
                        const next = new Set(current)
                        next.delete(row.canonical_model_id)
                        return next
                      })
                    }
                    setSelectedCanonicalIds((current) => {
                      const next = new Set(current)
                      if (selected) {
                        next.add(row.canonical_model_id)
                      } else {
                        next.delete(row.canonical_model_id)
                      }
                      return next
                    })
                  }}
                  onReplacementConfirmedChange={(confirmed) => {
                    setApplyResult(undefined)
                    setConfirmedConflictIds((current) => {
                      const next = new Set(current)
                      if (confirmed) {
                        next.add(row.canonical_model_id)
                      } else {
                        next.delete(row.canonical_model_id)
                      }
                      return next
                    })
                  }}
                />
              ))}
            </div>
          )}

          <div className='flex flex-col-reverse gap-2 sm:flex-row sm:items-center sm:justify-end'>
            <span className='text-muted-foreground text-sm'>
              {t('Selected')}: {selectedRows.length}
            </span>
            <Button
              type='button'
              onClick={handleApply}
              disabled={
                !serverEnabled ||
                candidateExpired ||
                selectedRows.length === 0 ||
                hasUnconfirmedConflict ||
                applyMutation.isPending
              }
            >
              {applyMutation.isPending
                ? t('Applying...')
                : t('Apply selected prices')}
            </Button>
          </div>
        </section>
      ) : null}
    </div>
  )
}
