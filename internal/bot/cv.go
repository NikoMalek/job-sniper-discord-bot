package bot

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/cv"
	"github.com/bwmarrin/discordgo"
)

// mensajes de usuario para /cv (efímeros, sin datos personales ajenos).
const (
	cvMsgUnchanged   = "Tu CV ya está guardado sin cambios: no se volvió a procesar."
	cvMsgReadFailed  = "No pude leer tu CV, intenta más tarde."
	cvMsgBYOKNoPDF   = "Tu clave de IA propia (BYOK) no soporta lectura de PDF. Usa `/cv texto` para pegar el contenido del CV en su lugar."
	cvMsgUploadLimit = "Has alcanzado el límite de 3 subidas de CV por día. Inténtalo de nuevo mañana."
	cvMsgInvalidFile = "El adjunto no es un PDF válido (máximo 5 MB y 3 páginas, desde Discord)."
)

// CVCommandDefinitions devuelve los comandos globales /cv subir|ver|borrar.
// Están disponibles para cualquier usuario (sin permiso de administrador).
func CVCommandDefinitions() []*discordgo.ApplicationCommand {
	subir := subCommand(
		"subir", "Sube tu CV (PDF, máximo 5 MB y 3 páginas) para extraer tu perfil con IA.",
		&discordgo.ApplicationCommandOption{
			Type:        discordgo.ApplicationCommandOptionAttachment,
			Name:        "archivo",
			Description: "Archivo PDF de tu currículum.",
			Required:    true,
		},
	)
	ver := subCommand("ver", "Muestra tu perfil de CV actual y sus palabras clave.")
	borrar := subCommand("borrar", "Elimina tu CV guardado.")
	return []*discordgo.ApplicationCommand{
		{
			Name:         "cv",
			Description:  "Gestiona tu currículum (subir, ver, borrar).",
			Options:      []*discordgo.ApplicationCommandOption{subir, ver, borrar},
			DMPermission: boolPointer(true),
			Contexts: &[]discordgo.InteractionContextType{
				discordgo.InteractionContextGuild,
				discordgo.InteractionContextBotDM,
				discordgo.InteractionContextPrivateChannel,
			},
			IntegrationTypes: &[]discordgo.ApplicationIntegrationType{
				discordgo.ApplicationIntegrationGuildInstall,
				discordgo.ApplicationIntegrationUserInstall,
			},
		},
	}
}

// handleCV routea los subcomandos de /cv.
func (c *Client) handleCV(
	ctx context.Context, interaction *discordgo.Interaction,
	data discordgo.ApplicationCommandInteractionData,
) (Response, error) {
	if c.cv == nil {
		return textResponse("El módulo de CV no está configurado."), nil
	}
	userID := interactionUserID(interaction)
	if userID == 0 {
		return textResponse("No se pudo identificar al usuario."), nil
	}
	switch subCommandName(data) {
	case "subir":
		return c.handleCVSubir(ctx, data, userID)
	case "ver":
		return c.handleCVVer(ctx, userID)
	case "borrar":
		return c.handleCVBorrar(ctx, userID)
	default:
		return textResponse("Usa `/cv subir`, `/cv ver` o `/cv borrar`."), nil
	}
}

// subCommandName devuelve el nombre del subcomando (data.Options[0]).
func subCommandName(data discordgo.ApplicationCommandInteractionData) string {
	if len(data.Options) > 0 && data.Options[0] != nil {
		return data.Options[0].Name
	}
	return ""
}

// findOption busca una opción por nombre dentro de una lista de opciones.
func findOption(options []*discordgo.ApplicationCommandInteractionDataOption, name string) *discordgo.ApplicationCommandInteractionDataOption {
	for _, opt := range options {
		if opt != nil && opt.Name == name {
			return opt
		}
	}
	return nil
}

func (c *Client) handleCVSubir(
	ctx context.Context,
	data discordgo.ApplicationCommandInteractionData, userID int64,
) (Response, error) {
	var attachID string
	if sub := findOption(data.Options, "subir"); sub != nil {
		if opt := findOption(sub.Options, "archivo"); opt != nil {
			attachID = optionStringValue(opt)
		}
	}
	if attachID == "" {
		return textResponse("No se adjuntó un archivo."), nil
	}
	if data.Resolved == nil || data.Resolved.Attachments == nil {
		return textResponse("No se pudo resolver el archivo adjunto."), nil
	}
	attachment := data.Resolved.Attachments[attachID]
	if attachment == nil || attachment.URL == "" {
		return textResponse("No se encontró el archivo adjunto."), nil
	}

	result, err := c.cv.Upload(ctx, userID, attachment.URL)
	if err != nil {
		switch {
		case errors.Is(err, cv.ErrCVUploadLimit):
			return textResponse(cvMsgUploadLimit), nil
		case errors.Is(err, cv.ErrBYOKNoPDF):
			return textResponse(cvMsgBYOKNoPDF), nil
		case errors.Is(err, cv.ErrNotCDN),
			errors.Is(err, cv.ErrInvalidPDF),
			errors.Is(err, cv.ErrPDFLarge),
			errors.Is(err, cv.ErrTooManyPages),
			errors.Is(err, cv.ErrCannotCount):
			return textResponse(cvMsgInvalidFile), nil
		default:
			// Error de la IA, JSON inválido o menos de 3 skills -> mensaje claro.
			return textResponse(cvMsgReadFailed), nil
		}
	}
	if result.Unchanged {
		return textResponse(cvMsgUnchanged), nil
	}
	return cvSummaryResponse(result), nil
}

func cvSummaryResponse(result *cv.UploadResult) Response {
	p := result.Profile
	skills := strings.Join(nonEmptyStrings(p.Skills), ", ")
	if len(skills) > 80 {
		skills = skills[:80] + "…"
	}
	keywordsRol := strings.Join(nonEmptyStrings(p.KeywordsRol), ", ")
	keywordsSkills := strings.Join(nonEmptyStrings(p.KeySkills), ", ")
	var content strings.Builder
	content.WriteString("Perfil de CV extraído:\n")
	content.WriteString("• Rol: " + p.Rol + "\n")
	content.WriteString("• Nivel: " + p.Nivel + " | Exp: " + strconv.Itoa(p.ExpAnios) + " años\n")
	content.WriteString("• Skills: " + skills + "\n")
	content.WriteString("• Idiomas: " + strings.Join(nonEmptyStrings(p.Idiomas), ", ") + "\n")
	content.WriteString("• Ubicación: " + p.Ubicacion + "\n")
	content.WriteString("• Modalidad: " + p.Modalidad + "\n")
	content.WriteString("• Busca: " + p.Busca + "\n")
	content.WriteString("\nPalabras clave (rol): " + keywordsRol + "\n")
	content.WriteString("Palabras clave (skills): " + keywordsSkills + "\n")
	content.WriteString("\nUsa `/keywords agregar|quitar|ver` para gestionar tus palabras clave (tipo rol|skill; máximo 15 en total).")
	return Response{Content: content.String(), Ephemeral: true}
}

func nonEmptyStrings(items []string) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it) != "" {
			out = append(out, it)
		}
	}
	return out
}

func (c *Client) handleCVVer(ctx context.Context, userID int64) (Response, error) {
	entry, err := c.cv.View(ctx, userID)
	if err != nil {
		if errors.Is(err, cv.ErrNoUserCV) {
			return textResponse("No tienes un CV guardado. Usa `/cv subir` para subir tu PDF."), nil
		}
		return textResponse("No pude leer tu CV guardado."), nil
	}
	content := "Tu CV guardado:\n" + entry.ProfileLine +
		"\nPáginas: " + strconv.Itoa(entry.Pages) +
		" | Subidas hoy: " + strconv.Itoa(entry.UploadsToday)
	return Response{Content: content, Ephemeral: true}, nil
}

func (c *Client) handleCVBorrar(ctx context.Context, userID int64) (Response, error) {
	deleted, err := c.cv.Delete(ctx, userID)
	if err != nil {
		return textResponse("No pude borrar tu CV."), nil
	}
	if !deleted {
		return textResponse("No tenías un CV guardado."), nil
	}
	return textResponse("Tu CV fue eliminado."), nil
}
