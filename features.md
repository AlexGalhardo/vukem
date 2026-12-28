# Transylo: ferramentas do CloudConvert e do iLovePDF, e transcrição

Data da pesquisa: 2026-12-28. Versões, licenças e preços abaixo valem nessa data.

## Conclusão

- O Transylo já tem **54 ferramentas** (37 de conversão no pipeline e 17 que rodam no navegador). No lado PDF, cobre **24 das 33** ferramentas da home do iLovePDF, mais parte de outra ("Digitalizar").
- O maior ganho por esforço está em **expor o que os motores já instalados fazem**: mais formatos de entrada de áudio (M4A), GIF para vídeo, OCR de imagem, juntar vídeos e áudios, conversões de Office pelo LibreOffice e extração de 7z/RAR/XZ/ZSTD em Go puro.
- **Transcrição** deve nascer local (`whisper.cpp` como subprocesso) com API opcional. Para legendas, a API precisa devolver marcação de tempo: o modelo atual recomendado da OpenAI (`gpt-transcribe`) **não documenta isso**, e a API do Claude **não aceita áudio**.
- **Rust:** só a vetorização colorida (vtracer) se justifica com clareza; ver "Candidatas a Rust". Depende de confirmação do dono.
- **Sem bom caminho offline:** CAD (DWG/DXF), formatos Apple iWork, criação de RAR e PDF para Word/Excel/PowerPoint com fidelidade ao layout.

## Fontes e critérios

- iLovePDF: a página [ilovepdf.com/pt](https://www.ilovepdf.com/pt) lista 33 ferramentas.
- CloudConvert: a [lista pública de formatos](https://api.cloudconvert.com/v2/convert/formats) tinha 2.517 pares de conversão, e a documentação lista as operações ([otimizar](https://cloudconvert.com/docs/raw/operations/optimize-files.md), [operações de PDF](https://cloudconvert.com/docs/raw/operations/pdf-operations.md), [capturar site](https://cloudconvert.com/docs/raw/operations/capture-website.md), [miniaturas](https://cloudconvert.com/docs/raw/operations/create-thumbnails.md), [metadados](https://cloudconvert.com/docs/raw/operations/file-metadata.md), [marca d'água](https://cloudconvert.com/docs/raw/operations/add-watermarks.md), [IA](https://cloudconvert.com/docs/raw/operations/ai.md)).
- "Já existe" foi conferido em `transylo/app/catalog/`, `app/tools/` e `internal/` (leitura apenas; havia outro trabalho em andamento no repositório).
- Licença, manutenção e versão das bibliotecas foram conferidas no GitHub de cada projeto. Manutenção recente não é garantia de qualidade: **nenhuma biblioteca nova foi executada nesta pesquisa**.
- Regra do repositório: todo motor externo é **subprocesso**, com timeout, kill da árvore e limites; **sem cgo** (`.claude/rules/engines.md`).
- **Ressalva de segurança:** os limites de recurso (`prlimit`) só existem no Linux (`internal/engine/sandbox_other.go`). No desktop Windows e macOS os motores rodam sem esses limites, o que pesa em toda ferramenta nova que abre arquivo de terceiros. O [`contrib/engine` do Vukem](https://github.com/AlexGalhardo/vukem/blob/main/docs/subsystems.md#external-binaries-contribengine) já aplica limites no Windows com Job Object; vale avaliar a troca antes de ampliar os formatos aceitos.

Legenda: **Origem** iLP = iLovePDF, CC = CloudConvert. **Esforço** S = até 2 dias, M = até 1 semana, L = várias semanas (estimativas, opinião). **Prioridade** P1, P2, P3 ou "Não".

## Inventário do que já existe

| Grupo | Ferramentas |
| --- | --- |
| Imagem (5) | `image-convert` (converter, redimensionar, cortar, girar, espelhar), `image-compress`, `pixels-to-svg`, `sprite-split`, `sprite-build` |
| Vídeo e áudio (6) | `video-convert`, `video-compress`, `video-clip` (cortar e recortar), `video-to-gif`, `audio-convert`, `video-download` |
| PDF (24, com `images-to-pdf`) | merge, split, extract-pages, remove-pages, organise, rotate, crop, images-to-pdf, word-to-pdf, powerpoint-to-pdf, excel-to-pdf, pdf-to-image, pdf-to-pdfa, pdf-to-text (texto ou Markdown), compress, repair, ocr, protect, unlock, compare, sign, page-numbers, watermark, forms |
| Arquivos (2) | `archive-create`, `archive-extract` (ZIP, TAR, TAR.GZ, GZ) |
| Navegador (17) | JSON, JSON Schema, conversão JSON/YAML/CSV/XML, diff, hash, senha, UUID/ULID, Base64, JWT, CPF/CNPJ, CEP, CNPJ, pessoa fictícia, tokens, limpeza de saída de LLM, custo de LLM, formato de chat |

Dois pontos que parecem faltar e **já funcionam**:

- **Extrair áudio de vídeo:** `audio-convert` já aceita MP4, WebM, MKV, MOV e AVI (`internal/audio/audio.go`, `MIMETypes`). Falta só o catálogo e a tela dizerem isso.
- **PDF para Markdown:** é a `pdf-to-text`.

## PDF

| Ferramenta | Origem | Já existe? | Como implementar | Offline? | Licença | Esforço | Prioridade |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Juntar, dividir, extrair, remover, organizar, girar, recortar | iLP, CC | Sim | qpdf | Sim | Apache-2.0 | — | — |
| Comprimir, reparar, PDF/A | iLP, CC | Sim | Ghostscript, qpdf | Sim | AGPL-3.0, Apache-2.0 | — | — |
| OCR, proteger, desbloquear, assinar, comparar, formulários, números de página, marca d'água | iLP, CC | Sim | OCRmyPDF, qpdf, Go | Sim | MPL-2.0, Apache-2.0 | — | — |
| JPG, Word, PowerPoint, Excel para PDF; PDF para JPG e Markdown | iLP, CC | Sim | Go, [LibreOffice](https://www.libreoffice.org), Poppler | Sim | MPL-2.0, GPL | — | — |
| Digitalizar para PDF | iLP | Parcial (`images-to-pdf` + `pdf-ocr`) | Encadear as duas num fluxo "digitalizar"; correção de perspectiva no canvas | Sim | — | S | P3 |
| HTML para PDF | iLP, CC | Não | Desktop: [`PrintToPDF` do MyGo](https://mygo.run/docs/windows.md) (sem motor extra; MyGo é beta). Servidor: [chromedp](https://github.com/chromedp/chromedp) com Chromium. Não usar [wkhtmltopdf](https://github.com/wkhtmltopdf/wkhtmltopdf), arquivado | Sim para arquivo local | MIT (chromedp) | M | P2 |
| PDF para Word | iLP, CC | Não | LibreOffice com filtro de importação de PDF (qualidade limitada, **não verificada**). Alternativas em Python: [Docling](https://github.com/docling-project/docling) ou [pdf2docx](https://github.com/ArtifexSoftware/pdf2docx), que depende do [PyMuPDF (AGPL)](https://github.com/pymupdf/PyMuPDF) | Sim | MIT (Docling); AGPL via PyMuPDF | L | P3 |
| PDF para Excel | iLP | Não | Extrair tabelas com [pdfplumber](https://github.com/jsvine/pdfplumber) ou [Camelot](https://github.com/camelot-dev/camelot) (Python) e gravar com [excelize](https://github.com/qax-os/excelize) (Go) | Sim | MIT, BSD-3-Clause | L | P3 |
| PDF para PowerPoint | iLP | Não | Renderizar cada página (Poppler, já presente) e montar um PPTX com uma imagem por slide, em Go. Fiel ao visual, **não editável**, e a tela precisa dizer isso | Sim | — | M | P3 |
| Editar PDF (texto, imagem, formas) | iLP | Não | [pdfcpu](https://github.com/pdfcpu/pdfcpu) (Go) para carimbar; o custo real é o editor visual | Sim | Apache-2.0 | L | P3 |
| Ocultar (redigir) | iLP, CC | Não | Caminho seguro: rasterizar as páginas marcadas, pintar as áreas, remontar e rodar OCR. Só cobrir com um retângulo **não remove o texto** | Sim | motores já presentes | M | P2 |
| Redação automática de dados pessoais | CC | Não | Regras para CPF, CNPJ, e-mail e telefone em Go, com revisão humana obrigatória; CC usa um modelo de IA ([doc](https://cloudconvert.com/docs/raw/operations/ai.md)) | Sim | — | M | P3 |
| PDF/X | CC | Não | Ghostscript (já presente); exige perfil ICC e validação | Sim | AGPL-3.0 | M | Não (sem público claro) |
| Resumir PDF com IA | iLP | Não | `pdf-to-text` + LLM (mesma interface de provedores da transcrição); local com [llama.cpp](https://github.com/ggml-org/llama.cpp) ou [Ollama](https://github.com/ollama/ollama) | Parcial | MIT | M | P2 |
| Traduzir PDF | iLP | Não | Texto/Markdown traduzido por LLM; offline com [Argos Translate](https://github.com/argosopentech/argos-translate) (Python). Preservar o layout original não tem caminho simples | Parcial | MIT | M (texto), L (layout) | P3 |

## Documentos, planilhas, apresentações, e-books e fontes

| Ferramenta | Origem | Já existe? | Como implementar | Offline? | Licença | Esforço | Prioridade |
| --- | --- | --- | --- | --- | --- | --- | --- |
| DOC/DOCX/ODT/RTF/TXT/HTML entre si | CC | Não (só para PDF) | [LibreOffice](https://www.libreoffice.org) já é motor; é escolher filtros de saída | Sim | MPL-2.0 | M | P2 |
| XLSX/XLS/ODS/CSV entre si | CC | Não | LibreOffice; para XLSX e CSV simples, [excelize](https://github.com/qax-os/excelize) | Sim | MPL-2.0, BSD-3-Clause | S–M | P2 |
| PPT/PPTX/ODP entre si e para imagens | CC | Não | LibreOffice, depois Poppler | Sim | MPL-2.0 | S | P3 |
| Markdown para HTML/PDF | CC | Não | [goldmark](https://github.com/yuin/goldmark) + impressão em PDF acima | Sim | MIT | S | P2 |
| RST, MD, DOCX e outros marcados | CC | Não | [Pandoc](https://github.com/jgm/pandoc) | Sim | **GPL-2.0** | M | P3 |
| LaTeX (TEX) para PDF | CC | Não | [Tectonic](https://github.com/tectonic-typesetting/tectonic) (**Rust**, sujeito a confirmação), um binário no lugar de uma instalação TeX. Baixa recursos sob demanda; [`--only-cached`](https://tectonic-typesetting.github.io/book/latest/v2cli/compile.html) exige cache pronto | Parcial | MIT | M | P3 |
| Pages, Numbers, Keynote, HWP, CAD etc. | CC | Não | Cobertura parcial no LibreOffice, **não verificada** formato a formato | — | — | — | Não |
| E-books (EPUB, MOBI, AZW3, FB2) | CC | Não | [Calibre](https://github.com/kovidgoyal/calibre) `ebook-convert`, como motor opcional instalado pelo usuário | Sim | **GPL-3.0** | M | P3 |
| Fontes (TTF, OTF, WOFF, WOFF2, EOT) | CC | Não | [tdewolff/font](https://github.com/tdewolff/font) (Go): lê os cinco e grava TTF/OTF e WOFF2. Gravar WOFF e EOT ficaria fora | Sim | MIT | S–M | P3 |
| CAD (DWG, DXF, DGN) | CC | Não | A lista de formatos do CloudConvert usa o motor `oda` ([ODA File Converter](https://www.opendesign.com/guestfiles/oda_file_converter); termos de redistribuição **não verificados**). Alternativa: [LibreDWG](https://github.com/LibreDWG/libredwg), GPL-3.0 e cobertura parcial | — | GPL-3.0 | L | Não |

## Imagens e vetores

| Ferramenta | Origem | Já existe? | Como implementar | Offline? | Licença | Esforço | Prioridade |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Converter e comprimir JPEG, PNG, WebP, AVIF, GIF, TIFF, HEIC, JXL | CC | Sim (conforme o build do libvips) | [libvips](https://github.com/libvips/libvips) | Sim | LGPL-2.1 | — | — |
| OCR de imagem para texto | CC | Não | Tesseract, já instalado para o PDF | Sim | Apache-2.0 | S | P1 |
| SVG para PNG/JPEG | CC | Não (o SVG é detectado, mas não está na tabela de formatos) | Acrescentar o SVG como entrada do [libvips](https://github.com/libvips/libvips), que usa o [librsvg](https://gitlab.gnome.org/GNOME/librsvg) quando presente no build. Bloquear referências externas e testar | Sim | LGPL | S | P1 |
| Foto/desenho para SVG (vetorizar) | CC | Parcial (só pixel art) | [vtracer](https://github.com/visioncortex/vtracer) em **Rust**, sujeito a confirmação (ver "Candidatas a Rust"; o CloudConvert também o usa). [potrace](https://potrace.sourceforge.net/) é GPL-2.0 ou posterior | Sim | MIT | S–M | P2 |
| Otimizar PNG sem perdas | CC | Parcial (`image-compress`) | Ajustar as opções do libvips. [oxipng](https://github.com/shssoichiro/oxipng) (Rust) não se qualifica sem medição | Sim | MIT | S | P3 |
| RAW de câmera (CR2, NEF, ARW, DNG) | CC | Não | `dcrawload` do libvips 8.18+ com [LibRaw](https://github.com/LibRaw/LibRaw). O Dockerfile fixa o libvips 8.16.1, então exige atualizar o motor | Sim | LGPL-2.1 ou CDDL | M | P3 |
| Gerar ICO e ICNS | CC | Não | [go-ico](https://github.com/sergeymakinen/go-ico), [icns](https://github.com/JackMordaunt/icns) | Sim | BSD-3-Clause, MIT | S | P2 |
| PSD, EPS, AI, XCF | CC | Não | ImageMagick ou Ghostscript; o projeto decidiu não instalar ImageMagick (`internal/image/format.go`) | Sim | varia | M | Não |
| CDR, VSD, EMF, WMF para SVG/PDF | CC | Não | LibreOffice Draw (cobertura **não verificada**) | Sim | MPL-2.0 | M | P3 |
| Marca d'água em imagem | CC | Não | libvips composite | Sim | LGPL-2.1 | S | P2 |
| Miniaturas de PDF, vídeo e imagem | CC | Parcial (`image-convert` redimensiona) | libvips, Poppler e ffmpeg já presentes | Sim | — | S | P3 |
| Ver e remover metadados (EXIF, XMP) | CC | Parcial (`image-convert` remove por padrão) | [ExifTool](https://github.com/exiftool/exiftool) como subprocesso, mais `ffprobe` | Sim | Artistic ou GPL (Perl) | S–M | P2 |

## Vídeo e áudio

| Ferramenta | Origem | Já existe? | Como implementar | Offline? | Licença | Esforço | Prioridade |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Converter, comprimir, cortar, vídeo para GIF, extrair áudio | CC | Sim | ffmpeg | Sim | GPL ([termos](https://ffmpeg.org/legal.html)) | — | — |
| M4A, AIFF, AMR, WMA como entrada de áudio | CC | Não | Incluir os tipos em `internal/detect` e `audio.MIMETypes`. M4A é o formato comum de gravação de celular | Sim | — | S | **P1** |
| GIF para vídeo | CC | Não | ffmpeg; aceitar `image/gif` em `video-convert` | Sim | — | S | P1 |
| Juntar vídeos ou áudios | CC ([merge](https://cloudconvert.com/docs/raw/operations/merge-files.md)) | Não | ffmpeg concat; reencodar quando os codecs diferem | Sim | — | M | P2 |
| Marca d'água e legendas no vídeo | CC | Não | ffmpeg `overlay` e `subtitles` | Sim | — | S–M | P2 |
| Transcrever áudio e vídeo | CC | Não | Seção própria abaixo | Sim (local) | MIT | L | **P1** |
| Texto para voz | CC | Não | [sherpa-onnx](https://github.com/k2-fsa/sherpa-onnx) com modelo [Kokoro](https://github.com/hexgrad/kokoro) (licença dos modelos e voz pt-BR **não verificadas**). [Piper atual](https://github.com/OHF-Voice/piper1-gpl) é GPL-3.0 | Sim | Apache-2.0 | M | P3 |
| Capturar site (PDF ou PNG) | CC | Não | Desktop: MyGo [`PrintToPDF` e `CapturePage`](https://mygo.run/docs/windows.md); servidor: chromedp. Precisa da mesma proteção contra SSRF do downloader | Não (precisa de rede) | MIT | M | P2 |

## Arquivos compactados

| Ferramenta | Origem | Já existe? | Como implementar | Offline? | Licença | Esforço | Prioridade |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Criar e extrair ZIP, TAR, TAR.GZ, GZ | CC | Sim | stdlib Go | Sim | BSD-3-Clause | — | — |
| Extrair 7z | CC | Não | [bodgit/sevenzip](https://github.com/bodgit/sevenzip), Go puro | Sim | BSD-3-Clause | S | P1 |
| Extrair RAR | CC | Não | [rardecode](https://github.com/nwaples/rardecode), Go puro | Sim | BSD-2-Clause | S | P1 |
| XZ, ZSTD, BZ2 | CC | Não | [ulikunitz/xz](https://github.com/ulikunitz/xz), [klauspost/compress](https://github.com/klauspost/compress), `compress/bzip2` (só leitura). O catálogo registra que XZ/ZSTD foram recusados por custar dependência: **reabrir a decisão** | Sim | BSD-3-Clause e outras permissivas | S | P2 |
| Vários formatos numa só API | CC | Não | [mholt/archives](https://github.com/mholt/archives) (7z e RAR só leitura) em vez de três bibliotecas; avaliar os limites contra zip bomb antes | Sim | MIT | S | alternativa |
| Criar 7z; CAB, ISO, DEB, RPM | CC | Não | [7-Zip](https://github.com/ip7z/7zip) como subprocesso | Sim | LGPL com restrição unRAR ([texto](https://github.com/ip7z/7zip/blob/main/DOC/License.txt)) | M | P3 |
| Criar RAR | CC | Não | Sem biblioteca livre | — | proprietário | — | Não |

## Candidatas a Rust (precisam de confirmação)

Pela regra do dono, **nada em Rust é escrito ou incorporado sem confirmação**, e nada deve ser implementado agora.

**Resposta curta:** só **uma** funcionalidade se qualifica com clareza (vetorização colorida) e uma segunda com ressalvas (LaTeX). Para todo o resto, uma biblioteca Go ou um motor já existente resolve.

Nos dois casos não haveria código Rust nosso: seriam binários prontos, de terceiros, executados como subprocesso.

| Item | 1. Vetorizar imagem colorida (foto ou desenho para SVG) | 2. LaTeX para PDF |
| --- | --- | --- |
| O que faz | Converte PNG/JPEG em caminhos SVG com várias cores | Compila `.tex` em PDF |
| Por que Rust ganha | O [README do vtracer](https://github.com/visioncortex/vtracer) afirma que ele trata imagens coloridas, ao contrário do Potrace, e usa um pipeline linear para alta resolução. É afirmação do autor; **não medimos** | Um binário no lugar de uma instalação TeX Live. Argumento de distribuição, não de desempenho |
| Componente | [vtracer](https://github.com/visioncortex/vtracer) (binário do crate `vtracer-cli`) | [Tectonic](https://github.com/tectonic-typesetting/tectonic) |
| Licença e manutenção | MIT; 1.1.0 em 2026-12-25 | MIT (com partes de várias licenças); 0.17.0 em 2026-07-27 |
| Ligação com o Go, sem cgo | Subprocesso pelo runner de motores | Subprocesso pelo runner de motores |
| Instalador | Cerca de 0,9 a 1,2 MiB compactado por sistema ([release](https://github.com/visioncortex/vtracer/releases)); não há binário Windows arm64 | Cerca de 10 a 20 MiB compactado ([release](https://github.com/tectonic-typesetting/tectonic/releases)), **mais** o pacote TeX, de tamanho **não verificado** |
| Build e CI | Sem toolchain Rust: baixar o binário em versão fixa, conferir SHA-256, registrar em `/licenses` | O mesmo, mais gerar e versionar o cache TeX |
| Alternativa sem Rust | `internal/pixelsvg` (Go) só serve a pixel art; [Potrace](https://potrace.sourceforge.net/) é GPL e só preto e branco | TeX Live como motor instalado pelo usuário, ou não oferecer |
| Ressalva | Nenhuma relevante além dos limites de recurso no desktop | Baixa recursos pela rede por padrão, o que **viola a regra** "sem rede para conversão"; só serve com [`--only-cached`](https://tectonic-typesetting.github.io/book/latest/v2cli/compile.html) e cache embarcado |
| Recomendação | **Confirmar** quando a release 4 chegar | **Não confirmar** agora; prioridade P3 |

**WASM em vez de binário:** o vtracer publica um pacote WASM para JavaScript, que poderia rodar direto na interface web, sem enviar a imagem ao servidor. Um build WASI para o [wazero](https://github.com/wazero/wazero) a partir do Go é **não verificado**. O wazero é mais lento que um binário nativo, e no iOS só interpreta.

**Avaliadas e descartadas:**

| Candidata | Por que não |
| --- | --- |
| [resvg](https://github.com/linebender/resvg) (SVG para imagem) | O libvips, já instalado, carrega SVG com librsvg. Só reconsiderar se o build de desktop não tiver o carregador ou se testes mostrarem falhas de renderização |
| [oxipng](https://github.com/shssoichiro/oxipng) (PNG sem perdas) | Ganho sobre o libvips não medido |
| Transcrição via `whisper-rs` | O [whisper.cpp](https://github.com/ggml-org/whisper.cpp) (C++) já resolve como subprocesso; o repositório [whisper-rs](https://github.com/tazz4843/whisper-rs) no GitHub está arquivado |
| PDF com [pdfium-render](https://github.com/ajrcarey/pdfium-render) | qpdf e Poppler já resolvem; em Go há o [go-pdfium](https://github.com/klippa-app/go-pdfium) |
| Markdown para PDF com [Typst](https://github.com/typst/typst) | goldmark mais impressão em PDF resolve |
| Fontes e arquivos compactados | Há bibliotecas em Go puro |

## Licenças que conflitam com um instalador de desktop

**Fato verificado:** os instaladores atuais levam **só o executável do app** (`desktop/packaging/windows/installer.nsi`, `scripts/build-windows.sh`); os motores são instalados pelo usuário. Enquanto for assim, o projeto não redistribui binários GPL/AGPL. Se um instalador ou gerenciador de motores passar a distribuí-los, mudam as obrigações (entregar o código-fonte correspondente, os textos das licenças e os avisos).

| Motor | Licença | Cuidado |
| --- | --- | --- |
| Ghostscript | AGPL-3.0 | O mais restritivo: a AGPL também alcança a versão web. A [página de licenciamento](https://ghostscript.com/licensing/) remete à Artifex; termos e preço comerciais **não verificados** |
| [MuPDF](https://github.com/ArtifexSoftware/mupdf), PyMuPDF, [go-fitz](https://github.com/gen2brain/go-fitz) | AGPL-3.0 | Evitar. Para renderizar PDF sem AGPL, há PDFium (go-pdfium) |
| ffmpeg (build com `--enable-gpl`), Poppler, ClamAV | GPL | Não embutir sem cumprir a GPL, ou usar um ffmpeg LGPL sem x264 ([checklist](https://ffmpeg.org/legal.html)) |
| Calibre, Pandoc, LibreDWG, Piper | GPL | Manter como opcionais, instalados pelo usuário |
| [Marker](https://github.com/datalab-to/marker) | Código Apache-2.0, **pesos do modelo com restrição comercial** | Não adotar sem ler a licença dos pesos |

Duas observações (interpretação, não parecer jurídico):

- Chamar um programa GPL como subprocesso costuma ser tratado como agregação, e não como obra derivada; o texto da FSF sobre agregação **não foi conferido** nesta pesquisa. Vale uma revisão antes de empacotar motores.
- O `README.md` do Transylo diz "Not for commercial use" por causa de GPL/AGPL. A GPL em si [permite vender cópias](https://www.gnu.org/licenses/gpl-faq.html#DoesTheGPLAllowMoney); o que ela impõe são condições de redistribuição. Vale revisar o aviso.

## Transcrição (áudio e vídeo para texto)

### Opção local (padrão recomendado)

[whisper.cpp](https://github.com/ggml-org/whisper.cpp) (MIT, v1.9.6) com o binário `whisper-cli` como subprocesso. Funciona offline e nada sai da máquina.

| Modelo | Disco | Memória aproximada |
| --- | --- | --- |
| tiny | 75 MiB | 273 MB |
| base | 142 MiB | 388 MB |
| small | 466 MiB | 852 MB |
| medium | 1,5 GiB | 2,1 GB |
| large | 2,9 GiB | 3,9 GB |

Tabela do [README do whisper.cpp](https://github.com/ggml-org/whisper.cpp/blob/master/README.md). Há também `large-v3-turbo` (1,5 GiB; 547 MiB quantizado) na [lista de modelos](https://github.com/ggml-org/whisper.cpp/blob/master/models/README.md).

**Velocidade em CPU (fonte publicada):** o [benchmark do faster-whisper](https://github.com/SYSTRAN/faster-whisper#benchmark) transcreveu 13 minutos com o modelo `small` em um Intel Core i7-12700K, 8 threads, beam 5: whisper.cpp v1.7.2 levou 2min05s (1.049 MB de RAM), cerca de 6 vezes o tempo real; faster-whisper int8 levou 1min42s. **Não verificado:** modelos maiores em CPU, notebooks mais fracos e a versão 1.9.6. Meça na máquina do usuário e mostre a estimativa a partir da própria medição.

Detalhes práticos:

- O `whisper-cli` pede WAV de 16 bits; converter com ffmpeg para 16 kHz mono.
- Saídas prontas: `-otxt`, `-osrt`, `-ovtt`, `-oj`. Para silêncio longo, `--vad` com o modelo Silero.
- Os binários prontos saem nas [releases](https://github.com/ggml-org/whisper.cpp/releases) numeradas `bNNNN` (Windows e Ubuntu); **não há CLI oficial para macOS** nelas, então o macOS exige build próprio ou Homebrew.
- O modelo é baixado sob demanda, com checksum, nunca embutido no instalador.
- **Por que não faster-whisper:** é Python; empacotar um runtime Python contraria a simplicidade do desktop.

### APIs externas

Preços em dólar, lidos nas páginas oficiais em 2026-12-28. "Por hora" é cálculo meu sobre o preço publicado.

| Provedor e modelo | Preço publicado | ≈ por hora | Limite de arquivo | Marca de tempo | Falantes |
| --- | --- | --- | --- | --- | --- |
| OpenAI `gpt-transcribe` ([guia](https://developers.openai.com/api/docs/guides/speech-to-text), [preços](https://developers.openai.com/api/docs/pricing)) | $0,0045/min | $0,27 | 25 MB | **Não documentada** | Não |
| Google `gemini-transcribe-1` ([guia](https://aistudio.google.com/docs/transcribe), [preços](https://aistudio.google.com/docs/pricing)) | $0,0019/min (áudio) + $0,0013/min (texto) | $0,19 | 8 h por requisição; [Files API](https://aistudio.google.com/docs/files) até 2 GB | Por palavra, em modo verbatim | Até 8, em áudios de até 15 min |
| ElevenLabs Scribe ([guia](https://elevenlabs.io/docs/overview/capabilities/speech-to-text), [preços](https://elevenlabs.io/pricing/api)) | $0,20/h | $0,20 | 5 GB, 15 h; aceita vídeo | Por palavra | Até 32 (v3) |
| Deepgram Nova-3 ([guia](https://developers.deepgram.com/docs/pre-recorded-audio), [preços](https://deepgram.com/pricing)) | $0,0043/min mono; $0,0052 multilíngue | $0,26–0,31 | 2 GB; erro 504 acima de 10 min de processamento | Por palavra | Incluído |
| Groq `whisper-large-v3-turbo` e `v3` ([guia](https://console.groq.com/docs/speech-to-text)) | $0,04/h; $0,111/h | $0,04; $0,11 | 25 MB (grátis), 100 MB (dev, acima de 25 MB por URL); mínimo cobrado de 10 s | Segmento e palavra | Não |

Alertas:

- **OpenAI:** `whisper-1`, `gpt-4o-transcribe` e `gpt-4o-mini-transcribe` [serão desligados em 2027-02-26](https://developers.openai.com/api/docs/deprecations). Marca de tempo só está documentada para o `whisper-1`. Não construa legendas sobre a OpenAI sem confirmar esse ponto de novo.
- **Gemini gratuito:** a página de preços indica que o conteúdo da faixa gratuita é usado para melhorar produtos; na paga, não. O app precisa avisar.
- **Retenção e uso de dados dos demais provedores:** não verificados.
- **Não avaliados:** AssemblyAI, Azure e AWS.

**Claude (Anthropic):** os modelos atuais aceitam [texto e imagem como entrada, não áudio](https://platform.claude.com/docs/en/models/overview). O papel do Claude é **depois** da transcrição: corrigir pontuação e nomes, resumir, extrair tarefas e traduzir. [Preços](https://platform.claude.com/docs/en/about-claude/pricing): Haiku 5.5 $0,10/$0,50 e Sonnet 5.6 $2/$10 por milhão de tokens de entrada/saída (Haiku para prompts até 100 mil tokens). Supondo 15 mil tokens de entrada e 15 mil de saída por hora de fala (**premissa minha, não medida**), limpar 1 hora custa cerca de $0,01 com Haiku e $0,18 com Sonnet.

**Sugestão de escolha (opinião):** local por padrão; Groq como opção barata; Gemini ou ElevenLabs quando precisar de falantes. Implementar primeiro local + um provedor, e só depois os outros.

### Interface de provedores em Go

Esboço para `transylo/internal/transcribe`:

```go
type Provider interface {
	Info() Info
	Transcribe(ctx context.Context, c Chunk, o Options) (Result, error)
}

type Info struct {
	ID             string
	Remote         bool          // o áudio sai da máquina
	MaxBytes       int64         // 0 = sem limite
	MaxDuration    time.Duration // por requisição
	WordTimestamps bool
	Diarization    bool
}

type Chunk struct {
	Path     string
	Offset   time.Duration // posição no arquivo original
	Duration time.Duration
	MIME     string
}

type Options struct {
	Language string // vazio = detectar
	Diarize  bool
}

type Segment struct {
	Start, End time.Duration
	Speaker    string
	Text       string
}

type Result struct {
	Language string
	Segments []Segment
}
```

Os provedores são registrados explicitamente (sem `init()`). Chamadas remotas usam `httpclient` do Vukem. O preço **não** fica no `Info`: fica numa tabela editável com a data da consulta, como a de `llm-cost`.

### Pipeline e divisão de arquivos longos

1. `ffprobe` lê duração e faixas; o tipo é conferido por magic bytes.
2. ffmpeg extrai só o áudio (`-vn -ac 1 -ar 16000`): WAV para o whisper.cpp; Opus ou MP3 em 32 kbps para APIs (25 MB comportam perto de 109 minutos, por cálculo).
3. Cortar em **silêncios** (filtro `silencedetect`, com saída estruturada a validar; a regra do repositório proíbe raspar stderr) em blocos de cerca de 10 minutos. Sem silêncio, cortar com 1–2 s de sobreposição e remover a repetição.
4. Cada bloco vira uma linha em SQLite (`conversion_id`, índice, offset, estado, provedor, resultado). Se o app fechar, retoma **sem pagar de novo** o que já voltou.
5. Somar o `Offset` de cada bloco às marcas de tempo.
6. Progresso: `queue.Progress(ctx, feitos/total, "transcrevendo")`; cancelar com `Queue.Cancel`.

**Limitação:** os rótulos de falante não continuam de um bloco para o outro. Com diarização, preferir um provedor que receba o arquivo inteiro, ou avisar.

### Exportação

- **TXT:** um parágrafo por pausa; opção de incluir horários e falantes.
- **SRT:** índice, `00:00:01,000 --> 00:00:03,500`, texto.
- **VTT:** cabeçalho `WEBVTT` e horários com ponto.
- Quebra de legendas em Go puro, com valores configuráveis (sugestão: até 42 caracteres por linha, 2 linhas, 7 s por legenda).
- Provedor sem marca de tempo só oferece TXT; a tela desabilita SRT e VTT e explica.

### Chaves de API

- Desktop com MyGo: [`mygo.Secrets`](https://mygo.run/docs/native.md#secrets) (Keychain, Credential Manager ou Secret Service), sem dependência nova.
- Web auto-hospedado: variável de ambiente, ou coluna cifrada (`orm.Encrypted`) com `APP_KEY`.
- Nunca em log, payload de job, exportação ou resposta ao frontend; a tela só mostra os últimos 4 caracteres.

### Consentimento, custo e privacidade

Antes de qualquer envio, por tarefa, com o botão de confirmação:

- provedor e link da política de dados;
- o que sai: **só o áudio extraído**, com tamanho e duração;
- custo estimado (duração × preço da tabela, considerando o mínimo cobrado por bloco), com a data do preço e a palavra "estimativa";
- opção "usar o modelo local" ao lado.

"Lembrar minha escolha" vale por provedor e pode ser revogado. Arquivos enviados a APIs com armazenamento (a Files API do Gemini guarda por 48 h) devem ser apagados ao terminar. A Apple exige [consentimento explícito antes de enviar dados a IA de terceiros](https://developer.apple.com/app-store/review/guidelines/) (5.1.2(i)), o que vale se houver versão móvel.

### Erros e novas tentativas

| Situação | Ação |
| --- | --- |
| 401 ou 403 | Falha permanente (`queue.ErrPermanent`); pedir nova chave |
| 400 (formato ou parâmetro) | Falha permanente, com a mensagem do provedor sem dados sensíveis |
| 413 | Refazer os blocos menores |
| 429 | Esperar o `Retry-After`. A fila do Vukem não permite escolher o atraso: fazer a espera dentro do handler, limitada, até existir `queue.RetryAfter` (ver `vukem-vs-laravel-go.md`) |
| 5xx, timeout, queda de rede | Backoff exponencial, poucas tentativas. Avisar que um envio interrompido **pode ter sido cobrado** |
| Provedor fora do ar | Não trocar de provedor sozinho: oferecer a troca e pedir consentimento de novo |

## Ordem proposta de releases

Cada release que muda a interface depende do design aprovado antes, pela regra do dono do projeto.

| Release | Conteúdo | Por quê |
| --- | --- | --- |
| 1. "Destravar motores" | M4A e outros áudios, GIF para vídeo, anunciar extração de áudio, OCR de imagem, extrair 7z e RAR, SVG para PNG | Quase tudo S, sem motor novo pesado |
| 2. "Transcrição" | whisper.cpp local, gerenciador de modelos, TXT/SRT/VTT, depois um provedor de API com consentimento e custo | Pedido explícito e maior valor |
| 3. "PDF e web" | HTML para PDF, captura de site, ocultar PDF, juntar vídeo e áudio, marca d'água em imagem e vídeo, ICO/ICNS, XZ/ZSTD | Completa o iLovePDF no que é viável |
| 4. "Escritório" | Conversões de Office, planilhas e Markdown; vetorização; metadados | Reaproveita LibreOffice |
| 5. "IA e extras" | Resumir e traduzir PDF e transcrições; PDF para PowerPoint; fontes; e-books; PDF para Word/Excel como pacote opcional | Dependências pesadas, por último |

Antes da release 2, resolver como o usuário de desktop **obtém os motores** (hoje ele instala cada um). Um gerenciador de motores com download, versão fixa e checksum beneficia todas as releases, mas traz a questão de redistribuição descrita em licenças.
