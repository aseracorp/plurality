import 'package:flutter/material.dart';

import '../../utils/textsafe.dart';
import 'package:flutter/services.dart';
import 'package:file_saver/file_saver.dart';
import 'package:share_plus/share_plus.dart';

class TextPreviewComponent extends StatelessWidget {
  final String content;
  final String summary;
  final bool mini;

  const TextPreviewComponent({
    Key? key,
    required this.content,
    required this.summary,
    this.mini = false,
  }) : super(key: key);

  @override
  Widget build(BuildContext context) {
    final isDarkMode = Theme.of(context).brightness == Brightness.dark;

    return Padding(
      key: ValueKey('text_${content.hashCode}'),
      padding: const EdgeInsets.only(bottom: 8.0),
      child: GestureDetector(
        onTap: () => {if (!mini) _showTextPreviewModal(context)},
        child: Container(
          width: mini ? 18 : 180,
          height: mini ? 15 : 150,
          decoration: BoxDecoration(
            color: isDarkMode ? Colors.grey[800] : Colors.grey[200],
            borderRadius: BorderRadius.circular(8.0),
          ),
          padding: const EdgeInsets.all(8.0),
          child: Text(
            softWrap: false,
            summary,
            style: TextStyle(
              color: isDarkMode ? Colors.grey[400] : Colors.grey[800],
              fontSize: 8.0,
            ),
          ),
        ),
      ),
    );
  }

  void _showTextPreviewModal(BuildContext context) {
    showDialog(
      context: context,
      builder: (BuildContext context) {
        final isDarkMode = Theme.of(context).brightness == Brightness.dark;

        return Dialog(
          insetPadding: const EdgeInsets.all(16.0),
          shape: RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(8.0),
          ),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              // Custom app bar
              Container(
                padding: const EdgeInsets.symmetric(vertical: 8, horizontal: 8),
                decoration: BoxDecoration(
                  color: isDarkMode ? Colors.grey[800] : Colors.grey[100],
                  borderRadius: const BorderRadius.only(
                    topLeft: Radius.circular(8.0),
                    topRight: Radius.circular(8.0),
                  ),
                ),
                child: Row(
                  mainAxisAlignment: MainAxisAlignment.spaceBetween,
                  children: [
                    IconButton(
                      icon: const Icon(Icons.close),
                      onPressed: () => Navigator.of(context).pop(),
                      padding: EdgeInsets.zero,
                      constraints: const BoxConstraints(),
                      iconSize: 20,
                    ),
                    const Text(
                      'Text Preview',
                      style: TextStyle(fontWeight: FontWeight.bold),
                    ),
                    Row(
                      children: [
                        IconButton(
                          icon: const Icon(Icons.copy),
                          onPressed: () {
                            Clipboard.setData(ClipboardData(text: content));
                            ScaffoldMessenger.of(context).showSnackBar(
                              const SnackBar(
                                content: Text('Text copied to clipboard'),
                              ),
                            );
                          },
                          padding: EdgeInsets.zero,
                          constraints: const BoxConstraints(),
                          iconSize: 20,
                        ),
                        const SizedBox(width: 10),
                        IconButton(
                          icon: const Icon(Icons.download),
                          onPressed: () async {
                            final bytes = Uint8List.fromList(content.codeUnits);
                            await FileSaver.instance.saveFile(
                              name:
                                  'text_${DateTime.now().millisecondsSinceEpoch}.txt',
                              bytes: bytes,
                            );

                            ScaffoldMessenger.of(context).showSnackBar(
                              const SnackBar(
                                content: Text('Text saved to download folder'),
                              ),
                            );
                          },
                          padding: EdgeInsets.zero,
                          constraints: const BoxConstraints(),
                          iconSize: 20,
                        ),
                        const SizedBox(width: 10),
                        IconButton(
                          icon: const Icon(Icons.share),
                          onPressed: () async {
                            final bytes = Uint8List.fromList(content.codeUnits);
                            await Share.shareXFiles(
                              [
                                XFile.fromData(
                                  bytes,
                                  name:
                                      'text_${DateTime.now().millisecondsSinceEpoch}.txt',
                                  mimeType: 'text/plain',
                                ),
                              ],
                              fileNameOverrides: ['text.txt'],
                            );
                          },
                          padding: EdgeInsets.zero,
                          constraints: const BoxConstraints(),
                          iconSize: 20,
                        ),
                      ],
                    ),
                  ],
                ),
              ),
              // Text content with scrolling
              Container(
                decoration: BoxDecoration(
                  color: isDarkMode ? Colors.grey[900] : Colors.white,
                  borderRadius: const BorderRadius.only(
                    bottomLeft: Radius.circular(8.0),
                    bottomRight: Radius.circular(8.0),
                  ),
                ),
                constraints: BoxConstraints(
                  maxHeight: MediaQuery.of(context).size.height * 0.75,
                ),
                padding: const EdgeInsets.all(16.0),
                child: SingleChildScrollView(
                  // Attachment content is up to the server's attachment size
                  // (hundreds of KB). One SelectableText over it is exactly
                  // the native text-layout load that crashes the Windows
                  // client; the modal shows a bounded view, copy/save below
                  // still hand over the full text.
                  child: SelectableText(
                    capForRender(content),
                    style: TextStyle(
                      fontSize: 14.0,
                      color: isDarkMode ? Colors.white : Colors.black,
                    ),
                  ),
                ),
              ),
            ],
          ),
        );
      },
    );
  }
}
