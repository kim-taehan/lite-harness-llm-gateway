// 목록 + 서랍 + 만들기·고치기 모달로 끝나는 화면(조직·프로젝트·태그·고객)의 공통 틀.
// 줄을 누르면 서랍에 표의 칸이 이름-값으로 나오고, 할 수 있는 일(고치기·화면별 일·삭제)이 모인다.
// 권한은 API 가 보고, 바꾸는 버튼은 관리자에게만 보인다

import { t } from './i18n.js'
import { el, modal, confirmDialog, searchBox, listDrawer, drawerPanel, facts, toolbar, loading, loadFailed, toast, toastError } from './ui.js'

/**
 * spec:
 *  createLabel, empty, lead(한 줄 설명, 선택)
 *  load() → 행 목록, idOf(행) → 고유 값, searchText(행) → 검색할 글, label(행) → 서랍 제목·확인창 이름
 *  columns: 표 칸(ui.table 과 같다). 서랍에도 같은 칸이 나온다
 *  form(row|null) → {nodes, read()} — 모달 본문과 API 에 보낼 값
 *  create(values), update(row, values), remove(row) — 없으면 그 일을 감춘다
 *  extraActions(row, reload) → 서랍에 더할 일 [{label, onclick}] (선택)
 *  extraSections(row, reload) → 서랍에 더할 칸 [{title, body}] (선택)
 */
export async function crudPage(root, s, spec) {
  let rows = []
  let query = ''
  const canWrite = s.isAdmin
  const view = listDrawer({
    columns: spec.columns, empty: spec.empty, idOf: spec.idOf,
    drawer: (row, close) => drawerPanel({
      head: { title: spec.label(row) }, onClose: close,
      sections: [{ body: facts(spec.columns.map((c) => [c.label, c.render(row)])) }, ...(spec.extraSections ? spec.extraSections(row, reload) : [])],
      actions: canWrite ? [
        spec.update ? { label: t('common.edit'), onclick: () => openForm(row) } : null,
        ...(spec.extraActions ? spec.extraActions(row, reload) : []),
      ].filter(Boolean) : [],
      danger: canWrite && spec.remove ? { label: t('common.delete'), onclick: () => remove(row) } : null,
    }),
  })
  const search = searchBox((q) => {
    query = q
    draw()
  })
  const createButton = canWrite && spec.create
    ? el('button', { class: 'btn primary', type: 'button', onclick: () => openForm(null) }, spec.createLabel)
    : null
  const body = el('div', {}, loading())
  root.append(toolbar(search, createButton), spec.lead ? el('p', { class: 'muted lead-line' }, spec.lead) : null, body)

  const draw = () => view.set(rows.filter((row) => !query || (spec.searchText(row) || '').toLowerCase().includes(query)))
  async function reload() {
    try {
      rows = (await spec.load()) || []
      body.replaceChildren(view.node)
      draw()
    } catch (error) {
      body.replaceChildren(loadFailed(error, reload))
    }
  }

  async function openForm(row) {
    try {
      const form = await spec.form(row)
      modal({
        title: row ? t('crud.edit', { name: spec.label(row) }) : spec.createLabel,
        body: el('div', {}, form.nodes),
        actions: [
          { label: t('common.cancel') },
          {
            label: t('common.save'), kind: 'primary', submit: true, onclick: async () => {
              const values = form.read()
              if (row) await spec.update(row, values)
              else await spec.create(values)
              await reload()
              toast(t('common.saved'))
            },
          },
        ],
      })
    } catch (error) {
      toastError(error)
    }
  }

  async function remove(row) {
    if (!(await confirmDialog(t('crud.deleteConfirm', { name: spec.label(row) }), { confirmLabel: t('common.delete') }))) return
    try {
      await spec.remove(row)
      view.close()
      await reload()
    } catch (error) {
      toastError(error)
    }
  }

  await reload()
}
