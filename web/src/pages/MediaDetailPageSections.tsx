import { ArrowLeft, Heart, Play, RefreshCw } from 'lucide-react'
import { Link } from 'react-router-dom'

import { PageBackButton } from '../components/PageBackButton'

import { ExternalPlayerButton } from '../components/ExternalPlayerButton'
import { ManualScrapeDialog } from '../components/ManualScrapeDialog'
import { MediaVersionSwitcher } from '../components/MediaVersionSwitcher'
import { MetadataEditDialog } from '../components/MetadataEditDialog'
import { OrganizeMediaDialog } from '../components/OrganizeMediaDialog'
import type { Media } from '../types'
import { isDirectStreamMedia } from './playerPageModel'
import { canContinuePlaying, continueButtonLabel, type MediaDetailResume } from './mediaDetailResumeModel'
import { MediaDetailAdminPanel } from './MediaDetailAdminPanel'
import { MediaDetailPoster } from './MediaDetailArtwork'
import { MediaDetailCast } from './MediaDetailCast'
import { MediaDetailMetadata } from './MediaDetailMetadata'
import { MediaDetailParts } from './MediaDetailParts'
import { mediaDetailScrapeMediaType } from './MediaDetailPageModel'

interface MediaDetailPlaybackActionsProps {
  media: Media
  favourite: boolean
  onToggleFavourite: () => void
  playTargetId?: string
  resume?: MediaDetailResume | null
}

interface MediaDetailMainContentProps extends MediaDetailPlaybackActionsProps {
  isAdmin: boolean
  scrapeEpisodeArtwork: boolean
  onScrapeEpisodeArtworkChange: (checked: boolean) => void
  onSmartScrape: () => void
  onManualScrape: () => void
  onMetadataEdit: () => void
  onOrganize: () => void
  onProbe: () => void
  onExportNFO: () => void
  onDelete: () => void
}

interface MediaDetailDialogsProps {
  media: Media
  manualScrapeOpen: boolean
  metadataEditOpen: boolean
  organizeOpen: boolean
  scrapeEpisodeArtwork: boolean
  onManualScrapeClose: () => void
  onMetadataEditClose: () => void
  onOrganizeClose: () => void
  onManualScrapeApplied: () => void
  onMetadataSaved: (media: Media) => void | Promise<void>
  onOrganized: () => void
}

interface MediaDetailManualScrapeDialogProps {
  open: boolean
  media: Media
  episodeArtwork: boolean
  onClose: () => void
  onApplied: () => void
}

export function MediaDetailLoading() {
  return (
    <div className="flex items-center justify-center py-48">
      <div className="h-8 w-8 animate-spin rounded-full border-4 border-gray-100 border-t-gray-900" />
    </div>
  )
}

export function MediaDetailMissing() {
  return (
    <div className="space-y-4 py-12 text-center">
      <PageBackButton label="返回上一页" className="mx-auto" />
      <div className="rounded-2xl border border-gray-200 bg-white py-16">
        <p className="text-gray-500">媒体资源已被移除或不存在</p>
      </div>
    </div>
  )
}

export function MediaDetailBackButton({ onBack }: { onBack: () => void }) {
  return (
    <div className="relative z-20 px-6 pt-6 sm:px-10 sm:pt-8">
      <button
        type="button"
        onClick={onBack}
        className="btn-ghost gap-2 bg-white/80 shadow-sm backdrop-blur hover:bg-white"
      >
        <ArrowLeft size={16} />
        <span>返回</span>
      </button>
    </div>
  )
}

export function MediaDetailPlaybackActions({
  media,
  favourite,
  onToggleFavourite,
  playTargetId,
  resume,
}: MediaDetailPlaybackActionsProps) {
  // 代表条目可能是 OVA/特别篇：有续播记录时优先打开历史命中的那一集（或那集的
  // 其它版本），并直接把「看到第几秒」写在按钮上。播放器仍会自己读 /resume。
  const resumeTarget = resume && canContinuePlaying(resume) ? resume : null
  const targetId = resumeTarget?.mediaId || media.id || playTargetId || ''
  return (
    <div className="flex flex-wrap items-center gap-2.5">
      <Link
        to={`/play/${targetId}`}
        state={{ from: `/media/${media.id}` }}
        className="btn-primary h-11 px-6 shadow-sm"
      >
        <Play size={16} fill="currentColor" />
        <span>{resumeTarget ? continueButtonLabel(resumeTarget) : '立即播放'}</span>
      </Link>

      {resumeTarget && (
        <Link
          to={`/play/${resumeTarget.mediaId}?restart=1`}
          state={{ from: `/media/${media.id}` }}
          className="btn-ghost h-11 px-4 text-sm"
          title="忽略续播进度，从 0 开始播放"
        >
          <span>从头播放</span>
        </Link>
      )}

      {!isDirectStreamMedia(media) && (
        <Link
          to={`/play/${targetId}?mode=hls`}
          state={{ from: `/media/${media.id}` }}
          className="btn-outline h-11 border-brand-500/30 px-5 text-[#c9954a] hover:border-brand-500 hover:bg-brand-50"
        >
          <RefreshCw size={14} />
          <span>HLS 兼容转码播放</span>
        </Link>
      )}

      <ExternalPlayerButton mediaId={targetId} />

      <button
        onClick={onToggleFavourite}
        className={
          'btn-outline h-11 gap-2 ' +
          (favourite
            ? '!border-red-200 !bg-red-50 !text-red-600 hover:!bg-red-100/50'
            : 'hover:border-red-200 hover:text-red-600 hover:bg-red-50/50')
        }
      >
        <Heart size={14} fill={favourite ? 'currentColor' : 'none'} />
        <span>{favourite ? '取消收藏' : '加入收藏'}</span>
      </button>
    </div>
  )
}

export function MediaDetailMainContent({
  media,
  isAdmin,
  favourite,
  playTargetId,
  resume,
  scrapeEpisodeArtwork,
  onToggleFavourite,
  onScrapeEpisodeArtworkChange,
  onSmartScrape,
  onManualScrape,
  onMetadataEdit,
  onOrganize,
  onProbe,
  onExportNFO,
  onDelete,
}: MediaDetailMainContentProps) {
  return (
    <div className="relative z-10 p-6 sm:p-10 flex flex-col md:flex-row gap-8 lg:gap-12">
      <MediaDetailPoster media={media} />

      <div className="min-w-0 flex-1 space-y-5">
        <MediaDetailMetadata media={media} />
        <MediaDetailParts media={media} />
        <div className="divider" />
        <div className="space-y-4">
          <MediaDetailPlaybackActions
            media={media}
            favourite={favourite}
            onToggleFavourite={onToggleFavourite}
            playTargetId={playTargetId}
            resume={resume}
          />
          <MediaVersionSwitcher media={media} />
        </div>
        <MediaDetailCast people={media.people} />
        {isAdmin && (
          <MediaDetailAdminPanel
            media={media}
            scrapeEpisodeArtwork={scrapeEpisodeArtwork}
            onScrapeEpisodeArtworkChange={onScrapeEpisodeArtworkChange}
            onSmartScrape={onSmartScrape}
            onManualScrape={onManualScrape}
            onMetadataEdit={onMetadataEdit}
            onOrganize={onOrganize}
            onProbe={onProbe}
            onExportNFO={onExportNFO}
            onDelete={onDelete}
          />
        )}
      </div>
    </div>
  )
}

export function MediaDetailDialogs({
  media,
  manualScrapeOpen,
  metadataEditOpen,
  organizeOpen,
  scrapeEpisodeArtwork,
  onManualScrapeClose,
  onMetadataEditClose,
  onOrganizeClose,
  onManualScrapeApplied,
  onMetadataSaved,
  onOrganized,
}: MediaDetailDialogsProps) {
  return (
    <>
      <MediaDetailManualScrapeDialog
        open={manualScrapeOpen}
        media={media}
        onClose={onManualScrapeClose}
        onApplied={onManualScrapeApplied}
        episodeArtwork={scrapeEpisodeArtwork}
      />
      <MetadataEditDialog
        open={metadataEditOpen}
        media={media}
        onClose={onMetadataEditClose}
        onSaved={onMetadataSaved}
      />
      <OrganizeMediaDialog
        open={organizeOpen}
        media={media}
        onClose={onOrganizeClose}
        onOrganized={onOrganized}
      />
    </>
  )
}

function MediaDetailManualScrapeDialog({
  open,
  media,
  episodeArtwork,
  onClose,
  onApplied,
}: MediaDetailManualScrapeDialogProps) {
  return (
    <ManualScrapeDialog
      open={open}
      media={media}
      defaultQuery={media.title}
      mediaType={mediaDetailScrapeMediaType(media)}
      scopeLabel={media.title}
      episodeArtwork={episodeArtwork}
      onClose={onClose}
      onApplied={onApplied}
    />
  )
}
